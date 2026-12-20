// Manager：reqproxy 的组装层——把 Store/Pool/Kernel/Health/订阅刷新粘在一起，
// 对外提供 DialProxy(uid, region) 与管理 API 的实现。
package reqproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"sync"
	"time"

	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/growthlimit"
	"workbuddy2api/internal/lifecycle"
)

// Config reqproxy 模块配置（config.json 的 reqproxy 块）。
type Config struct {
	StateFile         string        // 默认 ./data/reqproxy/state.json
	HealthInterval    time.Duration // 默认 15m
	LatencyTimeout    time.Duration // 默认 5s
	UnhealthyCooldown time.Duration // 默认 10m
	PortMin           int           // 槽位端口段，默认 31080
	PortMax           int           // 默认 31999
}

// DefaultConfig 默认配置。
func DefaultConfig() Config {
	return Config{
		StateFile:         "./data/reqproxy/state.json",
		HealthInterval:    15 * time.Minute,
		LatencyTimeout:    5 * time.Second,
		UnhealthyCooldown: 10 * time.Minute,
		PortMin:           31080,
		PortMax:           31999,
	}
}

// Event 事件流条目（环形缓冲）。
type Event struct {
	ID   int64     `json:"id"`
	At   time.Time `json:"at"`
	Kind string    `json:"kind"` // slot-switch|node-removed|sub-refresh|warn|info
	Msg  string    `json:"msg"`
}

// Manager 模块门面。
type Manager struct {
	sharedStandby bool
	initialized   chan struct{}
	cfg           Config
	store         *Store
	pool          *Pool
	kernel        *Kernel
	health        *Health

	// 事件环形缓冲
	evMu   sync.Mutex
	events []Event
	evNext int64

	// 订阅刷新循环
	subStop chan struct{}
	subDone chan struct{}

	// 账号清单（预热用；main 注入，nil = 关闭预热）
	acctMu  sync.RWMutex
	acctSrc AccountSource

	// 真实首字测速（用指定分组的账号打最小对话）。
	ttfb *TTFBProber

	// 自动首字扫描循环（ttfb_group 非空时取代周期连通性测速）
	scanStop chan struct{}
	scanDone chan struct{}

	// 内核热替换期间的槽位出站保护
	nodeUpdateMu sync.Mutex // orders each local node mutation and its kernel diff
	kernMu       sync.Mutex
	bgMu         sync.Mutex
	background   bool
	closed       bool
	warmDone     chan struct{}
	closeOnce    sync.Once
	closeErr     error
	initOnce     sync.Once
	listenIP     string
	localTargets map[string]string
	localPorts   map[string]int

	// Task-private slots are absent from business bindings and survive normal
	// rebalancing. Only their owner or manager shutdown can remove them.
	growthBudget *growthlimit.Budget
	growthMu     sync.Mutex
	growthClosed bool
	growthSlots  map[string]int
	growthLookup func(context.Context, string) ([]net.IPAddr, error)
}

// NewManager 构建并启动模块。kernel 为 nil 时纯逻辑模式（测试）。
func NewManager(cfg Config, kernel *Kernel) (*Manager, error) {
	return newManager(cfg, kernel, nil, "127.0.0.1", true)
}

func newManager(cfg Config, kernel *Kernel, shared *coordination.Store, listenIP string, owner bool) (*Manager, error) {
	if cfg.StateFile == "" {
		cfg = DefaultConfig()
	}
	store, err := NewStore(cfg.StateFile)
	if err != nil {
		return nil, err
	}
	if shared != nil {
		if err = store.enableShared(shared, owner); err != nil {
			return nil, errors.Join(err, store.Close())
		}
	}
	m := &Manager{
		sharedStandby: shared != nil && !owner,
		listenIP:      listenIP,
		localTargets:  map[string]string{},
		localPorts:    map[string]int{},
		initialized:   make(chan struct{}),
		cfg:           cfg,
		store:         store,
		kernel:        kernel,
		subStop:       make(chan struct{}),
		subDone:       make(chan struct{}),
		scanStop:      make(chan struct{}),
		scanDone:      make(chan struct{}),
	}
	m.pool = NewPool(store, cfg.PortMin, cfg.PortMax)
	if shared != nil {
		store.mu.local.Lock()
		store.mu.pool = m.pool
		m.pool.nodes = store.mu.nodes
		store.mu.local.Unlock()
	}
	if cfg.UnhealthyCooldown > 0 {
		m.pool.SetUnhealthyCooldown(cfg.UnhealthyCooldown)
	}
	m.ttfb = NewTTFBProber(m.pool, m)

	hcfg := HealthConfig{
		Interval:          cfg.HealthInterval,
		Timeout:           cfg.LatencyTimeout,
		UnhealthyCooldown: cfg.UnhealthyCooldown,
		RegionTargets: map[string]string{
			"cn":     "https://copilot.tencent.com",
			"global": "https://www.workbuddy.ai",
		},
	}
	m.health = NewHealth(hcfg, m.pool, m)

	// 自动首字测速开启（ttfb_group 非空）时，周期连通性 HEAD 让位：
	// 健康维护（摘除/预热/再平衡）改由扫描循环一圈结束后触发。
	m.health.SetSkipRound(func() bool {
		var group string
		m.store.View(func(st *State) { group = st.Rules.TTFBGroup })
		return group != ""
	})

	// 启动时的槽位内核恢复延后到订阅刷新完成（节点池就绪后才有 outbound
	// 可接），见下面的启动 goroutine。
	// 每轮测速结束后：修正坏节点槽位 → 预热未绑定账号 → 负载再平衡
	// （修正优先：先清掉押错的，预热/均衡再基于干净状态）
	m.health.SetAfterRound(func() {
		m.fixupUnhealthySlots()
		m.PrewarmIfDue()
		m.Rebalance()
	})
	if owner {
		if err := m.ActivateBackground(); err != nil {
			m.kernel = nil // The caller retains ownership until construction succeeds.
			return nil, errors.Join(err, m.CloseChecked())
		}
	} else {
		if err := m.restoreSlots(); err != nil {
			m.kernel = nil // The caller retains ownership until construction succeeds.
			return nil, errors.Join(err, m.CloseChecked())
		}
		m.initOnce.Do(func() { close(m.initialized) })
	}
	return m, nil
}

func (m *Manager) ActivateBackground() error {
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	if m.closed {
		return errors.New("proxy manager closed")
	}
	if m.background {
		return nil
	}
	if err := m.SharedError(); err != nil {
		return err
	}
	// A promoted standby already installed listeners before readiness. With
	// a complete manual pool, avoid a second full rebuild and hundreds of
	// contending shared-state writes at the instant of background handoff.
	warm := false
	if m.sharedStandby && m.kernel != nil {
		m.store.View(func(st *State) {
			warm = reusableManualPool(st, m.pool.nodes, time.Now(), m.health.cfg.Interval)
		})
		if err := m.SharedError(); err != nil {
			return err
		}
	}
	m.background = true
	m.warmDone = make(chan struct{})
	m.health.start(!warm)
	go m.subscriptionLoop()
	go m.autoTTFBScanLoop()
	if warm {
		close(m.warmDone)
		return nil
	}
	// 启动恢复：订阅的节点池是内存态（state.json 不存节点定义），
	// 启动时刷新全部订阅拉回节点，然后恢复槽位指向 + 预热。
	// 顺序：refresh（节点入池）→ restoreSlots（内核接回）→ prewarm。
	// 注意：先拷出订阅 ID 再刷新——RefreshSubscription 内部要拿 Store.mu，
	// 不能在 View 回调（已持锁）里调用（自死锁，线上抓过）。
	lifecycle.Go(func() {
		defer close(m.warmDone)
		defer m.initOnce.Do(func() { close(m.initialized) })
		var subIDs []string
		m.store.View(func(st *State) {
			for _, sub := range st.Subscriptions {
				subIDs = append(subIDs, sub.ID)
			}
		})
		// 无条件先重建一次池：manual 节点不依赖任何订阅。
		// 否则"无订阅/订阅全挂"时 manual 节点不进池——WebUI 节点列表
		// 为空，看起来像手动节点被自动删掉。
		m.rebuildPool()
		for _, id := range subIDs {
			if err := m.RefreshSubscription(id); err != nil {
				// 刷新失败（网络/订阅失效）：槽位保持原指向，事件告警
			}
		}
		if m.kernel != nil {
			m.restoreSlots()
		}
		// 等 main 注入 acctSrc（SetAccounts 在 NewManager 之后调用）
		select {
		case <-time.After(2 * time.Second):
			m.PrewarmIfDue()
		case <-m.subStop:
		}
	})
	return nil
}

// Close preserves the legacy API. Shutdown paths use CloseChecked.
func (m *Manager) Close() { _ = m.CloseChecked() }

func (m *Manager) CloseChecked() error {
	m.closeOnce.Do(func() {
		m.bgMu.Lock()
		m.closed = true
		background := m.background
		m.bgMu.Unlock()
		m.closeGrowthRoutes()
		if background {
			close(m.subStop)
			close(m.scanStop)
			m.health.Stop()
			<-m.subDone
			<-m.scanDone
			// Standby restore may already have signaled initialized.
			<-m.warmDone
		}
		var kernelErr error
		if m.kernel != nil {
			kernelErr = m.kernel.Close()
		}
		m.closeErr = errors.Join(kernelErr, m.store.Close())
	})
	return m.closeErr
}

// autoTTFBScanLoop 自动真实首字扫描：ttfb_group 非空时，按规则里的节奏
// 参数（间隔/并发/超时/模型）慢慢扫完全池，取代周期连通性 HEAD。
//
// 设计取向（见 rules.TTFBGroup 注释）：自动测速时效性要求不高——一次只
// 测一小批节点，批间停顿，账号额度和代理压力摊开。一轮扫完做一次
// 摘除/预热/再平衡（与健康测速的 after 回调同一组动作）。
//
// 游标 cursor 是节点 ID 排序后的数组下标，扫到尾回卷。分组或参数变更
// 下一拍即生效（每拍重读规则），游标不重置。
func (m *Manager) autoTTFBScanLoop() {
	defer close(m.scanDone)
	var (
		cursor                        int // 节点数组游标（下标，非节点 ID）
		acctIdx                       int // 账号轮转游标
		roundDone                     bool
		roundOK, roundFail, roundSkip int
	)
	const idlePoll = 5 * time.Second // 分组为空时的空转周期
	for {
		var rules Rules
		m.store.View(func(st *State) { rules = st.Rules })
		if rules.TTFBGroup == "" {
			cursor, acctIdx, roundDone = 0, 0, false
			select {
			case <-time.After(idlePoll):
			case <-m.scanStop:
				return
			}
			continue
		}
		// 到点跑一批。批之间停 interval 秒（第一拍之前也停，避免启动
		// 瞬间/规则刚保存就打出去）。
		select {
		case <-time.After(time.Duration(rules.TTFBIntervalSeconds) * time.Second):
		case <-m.scanStop:
			return
		}
		done, admitted := lifecycle.Default.Enter()
		if !admitted {
			continue
		}
		cursor, acctIdx, roundDone, roundOK, roundFail, roundSkip =
			m.scanOneTick(rules, cursor, acctIdx, roundDone, roundOK, roundFail, roundSkip)
		done()
	}
}

// scanOneTick 扫描循环的一拍：取批 → 探测 → 记账 → 圈尾联动。
// 抽成方法便于测试（不睡真实间隔）。返回更新后的游标与轮内计数。
func (m *Manager) scanOneTick(rules Rules, cursor, acctIdx int, roundDone bool, roundOK, roundFail, roundSkip int) (int, int, bool, int, int, int) {
	// 手动测速在跑：让路（共用账号池，叠加会打满额度）。不排队补测。
	if !m.ttfb.tryAcquire() {
		return cursor, acctIdx, roundDone, roundOK, roundFail, roundSkip
	}
	defer m.ttfb.release()
	// 取一批节点（按 ID 排序，游标推进；池变化时游标按 ID 重新对齐）。
	nodes := m.pool.NodesSnapshot()
	if len(nodes) == 0 {
		return cursor, acctIdx, roundDone, roundOK, roundFail, roundSkip
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	if cursor >= len(nodes) {
		cursor = 0
	}
	batch := make([]Node, 0, rules.TTFBConcurrency)
	for len(batch) < rules.TTFBConcurrency && cursor < len(nodes) {
		batch = append(batch, nodes[cursor])
		cursor++
	}
	// 一圈扫完的边界：cursor 回卷前记录，下一拍从 0 开始。
	wrapped := cursor >= len(nodes)

	// 取分组账号（每拍重取：账号池/分组会变），按 acctIdx 轮转。
	accounts := m.ttfbAccountsLocked(rules.TTFBGroup)
	if len(accounts) == 0 {
		m.emitScanWarnOnce("分组 %q 里没有可用账号，自动首字测速暂停", rules.TTFBGroup)
		return cursor, acctIdx, roundDone, roundOK, roundFail, roundSkip
	}
	m.clearScanWarn()
	picked := make([]TTFBAccount, len(batch))
	for i := range batch {
		picked[i] = accounts[(acctIdx+i)%len(accounts)]
	}
	acctIdx = (acctIdx + len(batch)) % len(accounts)

	results := m.ttfb.probeBatch(context.Background(), batch, picked, rules.TTFBModel, time.Duration(rules.TTFBTimeoutSeconds)*time.Second)
	for _, r := range results {
		switch {
		case r.Error == "":
			roundOK++
		case r.Skipped:
			roundSkip++
		default:
			roundFail++
		}
	}

	if wrapped && !roundDone {
		// 一圈结束：汇总 + after（摘除坏槽 → 预热 → 再平衡），与
		// 健康测速轮的 after 完全同一组动作。
		m.emit("info", fmt.Sprintf("自动首字测速完成一轮：%d 成功 / %d 失败 / %d 跳过（账号侧）", roundOK, roundFail, roundSkip))
		roundOK, roundFail, roundSkip = 0, 0, 0
		roundDone = true
		m.afterProbeRound()
	}
	if wrapped {
		cursor = 0
		roundDone = false
	}
	return cursor, acctIdx, roundDone, roundOK, roundFail, roundSkip
}

// ttfbAccountsLocked 取分组账号（src 注入的来源）。独立小函数便于测试替换。
func (m *Manager) ttfbAccountsLocked(group string) []TTFBAccount {
	return m.ttfb.accounts(group)
}

// afterProbeRound 一轮探测后的联动（与健康测速的 after 相同）。
func (m *Manager) afterProbeRound() {
	m.fixupUnhealthySlots()
	m.PrewarmIfDue()
	m.Rebalance()
}

// scanWarnMu / scanWarnState：分组无账号的告警去重（同一状态只发一次）。
var scanWarnMu sync.Mutex
var scanWarnState string

func (m *Manager) emitScanWarnOnce(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	scanWarnMu.Lock()
	if scanWarnState == msg {
		scanWarnMu.Unlock()
		return
	}
	scanWarnState = msg
	scanWarnMu.Unlock()
	m.emit("warn", msg+"（恢复后自动继续）")
}

func (m *Manager) clearScanWarn() {
	scanWarnMu.Lock()
	scanWarnState = ""
	scanWarnMu.Unlock()
}

// DialProxy upstream 钩子：返回该账号应走的本地代理端口。
// (nil, nil) = 直连（模块关闭/空池降级）；err = 无可用节点（D4）。
func (m *Manager) DialProxy(uid, region string) (*url.URL, error) {
	route, err := m.selectRequestProxy(uid, region)
	if err != nil {
		return nil, err
	}
	if route.port == 0 {
		return nil, nil // 模块关闭或空池降级直连
	}
	port := route.port
	if m.store.mu.shared != nil {
		if m.kernel != nil {
			port, err = m.installRequestRoute(uid, route)
			if err != nil {
				return nil, err
			}
		}
	} else if route.op != nil && m.kernel != nil {
		// Kernel installation stays outside the authoritative transaction.
		if err := m.applyKernelOp(*route.op); err != nil {
			m.rollbackKernelSlot(uid, route.op.SlotID)
			return nil, fmt.Errorf("内核开槽失败: %w", err)
		}
		m.emit("info", fmt.Sprintf("账号 %s 新建槽位 %s (port %d) 指向节点 %s", uid, route.op.SlotID, route.op.Port, route.op.NodeSpec.Name))
	}
	// These counters are process-local telemetry, never shared authority. Count
	// only after successful kernel installation and reject any intervening fence.
	if err := m.countSelectedRequest(uid, route); err != nil {
		return nil, err
	}
	return mustParseURL(fmt.Sprintf("http://%s:%d", m.ProxyHost(), port)), nil
}

// rollbackSlotBindings 撤掉所有指向该槽位的绑定并删除槽位记录。
// 用于重分配/再平衡：一次建槽可能承接了多个账号，建槽失败时整槽回滚。
func (m *Manager) rollbackSlotBindings(slotID string) {
	if m.kernel != nil {
		m.kernMu.Lock()
		_ = m.kernel.RemoveSlot(slotID)
		m.kernMu.Unlock()
	}
	slots, views := m.pool.Views()
	_ = slots
	for _, v := range views {
		if v.SlotID == slotID {
			m.pool.RollbackAssign(v.UID, slotID)
		}
	}
	m.pool.RemoveSlotRecord(slotID)
}

// rollbackKernelSlot 内核开槽失败后撤掉刚写下的绑定和槽位记录。
// 内核侧也清一次：AddSlot 可能已经建了 inbound/路由、只在出站那一步失败，
// 不删的话残留 inbound 会占着端口，下次重试还是失败。
func (m *Manager) rollbackKernelSlot(uid, slotID string) {
	if m.kernel != nil {
		m.kernMu.Lock()
		_ = m.kernel.RemoveSlot(slotID)
		m.kernMu.Unlock()
	}
	m.pool.RollbackAssign(uid, slotID)
}

// applyKernelOp 执行内核操作（add-slot / retarget）。
func (m *Manager) applyKernelOp(op KernelOp) error {
	if m.store.mu.shared != nil {
		_, err := m.ensureLocalSlotSpec(Slot{ID: op.SlotID, Port: op.Port}, op.NodeSpec)
		return err
	}
	m.kernMu.Lock()
	defer m.kernMu.Unlock()
	switch op.Kind {
	case "add-slot":
		return m.kernel.AddSlot(op.SlotID, op.Port, op.NodeSpec)
	case "retarget":
		return m.kernel.RetargetSlot(op.SlotID, op.NodeSpec)
	default:
		return fmt.Errorf("未知内核操作 %q", op.Kind)
	}
}

// restoreSlots 恢复内核槽位：对 state 里的每个槽位，其节点已在池里但内核
// 还没这个槽位时 AddSlot。幂等（已存在的先 Remove 再 Add），可安全重入——
// 订阅刷新成功后、周期兜底时都再调一次，保证节点池就绪后槽位最终被接上。
func (m *Manager) restoreSlots() error {
	if m.kernel == nil {
		return nil
	}
	slots, _ := m.pool.Views()
	nodes := indexNodes(m.pool.NodesSnapshot())
	if m.store.mu.shared != nil {
		for _, s := range slots {
			if node, ok := nodes[s.NodeID]; ok {
				if _, err := m.ensureLocalSlotSpec(s, node.NodeSpec); err != nil {
					return err
				}
			}
		}
		return m.SharedError()
	}
	// 内核操作统一走 kernMu（与 applyNodeDiff/fixup 的锁序一致：kernMu → kernel.mu）
	m.kernMu.Lock()
	defer m.kernMu.Unlock()
	var firstError error
	for _, s := range slots {
		if s.NodeID == "" {
			continue
		}
		node, ok := nodes[s.NodeID]
		if !ok {
			continue // 节点已消失，等订阅刷新/健康检查处理
		}
		if m.kernel.HasSlot(s.ID) {
			continue // 内核里已有（正常路径），不动
		}
		if err := m.kernel.AddSlot(s.ID, s.Port, node.NodeSpec); err != nil {
			m.emit("warn", fmt.Sprintf("恢复槽位 %s 失败: %v", s.ID, err))
			if firstError == nil {
				firstError = err
			}
		}
	}
	return firstError
}

// RefreshSubscription 手动/定时刷新一个订阅。
// 返回节点增减摘要。sourceID = 订阅 ID。
func (m *Manager) RefreshSubscription(subID string) error {
	var sub *Subscription
	m.store.View(func(st *State) {
		for i := range st.Subscriptions {
			if st.Subscriptions[i].ID == subID {
				cp := st.Subscriptions[i]
				sub = &cp
			}
		}
	})
	if err := m.SharedError(); err != nil {
		return err
	}
	if sub == nil {
		return fmt.Errorf("订阅 %s 不存在", subID)
	}
	res, err := FetchSubscription(sub.URL)
	if err != nil {
		m.store.Update(func(st *State) {
			for i := range st.Subscriptions {
				if st.Subscriptions[i].ID == subID && st.Subscriptions[i].URL == sub.URL {
					st.Subscriptions[i].LastStatus = "error"
					st.Subscriptions[i].LastError = err.Error()
					st.Subscriptions[i].LastRefreshedAt = time.Now()
				}
			}
		})
		m.emit("warn", fmt.Sprintf("订阅 %s 刷新失败: %v", sub.Name, err))
		// 刷新失败也要重建池：manual 节点和其他订阅（含本订阅上一轮）的
		// 节点不依赖本次拉取。否则订阅一挂，手动导入的节点跟着从池里
		// "消失"（WebUI 节点列表只显示池快照，看起来像被自动删掉）。
		m.rebuildPool()
		return err
	}
	diff, err := m.replaceSubscriptionNodes(subID, sub.URL, res)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("订阅 %s 刷新: +%d -%d ~%d", sub.Name, len(diff.Added), len(diff.Removed), len(diff.Changed))
	for _, w := range res.Warnings {
		msg += "；" + w
	}
	m.emit("sub-refresh", msg)
	// 刷新后：恢复悬空槽位（节点刚入池）→ 预热未绑定账号。
	// 悬空槽位 = state 里有槽位但内核里没有（启动时订阅还没刷成功的窗口）。
	if m.kernel != nil {
		m.restoreSlots()
	}
	// 同步预热：任务（动画）结束时刷新+预热必须都已落地。
	// 旧版 go 异步预热会在动画停止后才生效，造成"完成了但槽位还没建"。
	m.PrewarmIfDue()
	return nil
}

// applyNodeDiff 把节点池 diff 应用到内核。
func (m *Manager) applyNodeDiff(diff NodeDiff) {
	if m.kernel == nil {
		return
	}
	m.kernMu.Lock()
	defer m.kernMu.Unlock()
	for _, n := range diff.Added {
		if err := m.kernel.AddNodeOutbound(n); err != nil {
			// 节点定义无法生成出站（如端口/参数类型错误）：告警而不是静默吞掉，
			// 否则节点留在池里但内核无出站，测速必然失败且无从排查。
			m.emit("warn", fmt.Sprintf("节点 %s 添加出站失败: %v", n.Name, err))
		}
	}
	for _, id := range diff.Removed {
		_ = m.kernel.RemoveNodeOutbound(id)
		// 指向它的槽位换指向
		slots, _ := m.pool.Views()
		for _, s := range slots {
			if s.NodeID == id {
				if op, err := m.pool.Retarget(s.ID, s.Region); err == nil && op != nil {
					if err := m.kernel.RetargetSlot(op.SlotID, op.NodeSpec); err == nil {
						m.emit("slot-switch", fmt.Sprintf("槽位 %s 从节点 %s 切换（节点消失）", s.ID, id))
					}
				}
			}
		}
	}
	for _, n := range diff.Changed {
		// 定义变更：更新节点 outbound + 指向它的槽位 outbound（指向不变）
		_ = m.kernel.RemoveNodeOutbound(n.ID)
		if err := m.kernel.AddNodeOutbound(n); err != nil {
			m.emit("warn", fmt.Sprintf("节点 %s 更新出站失败: %v", n.Name, err))
		}
		slots, _ := m.pool.Views()
		for _, s := range slots {
			if s.NodeID == n.ID {
				if err := m.kernel.RetargetSlot(s.ID, n); err != nil {
					m.emit("warn", fmt.Sprintf("槽位 %s 更新出站失败: %v", s.ID, err))
				}
			}
		}
	}
}

// subscriptionLoop 定时刷新所有 auto_refresh 订阅。
func (m *Manager) subscriptionLoop() {
	defer close(m.subDone)
	var refreshes sync.WaitGroup
	defer refreshes.Wait()
	t := time.NewTicker(1 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			// 先拷出到期订阅（回调内只读快照），锁外刷新——
			// RefreshSubscription 内部要拿 Store.mu，不能在 View 回调里同步调用。
			var due []string
			m.store.View(func(st *State) {
				for _, sub := range st.Subscriptions {
					if !sub.AutoRefresh {
						continue
					}
					dur, err := time.ParseDuration(sub.Interval)
					if err != nil || dur <= 0 {
						dur = time.Hour
					}
					if time.Since(sub.LastRefreshedAt) >= dur {
						due = append(due, sub.ID)
					}
				}
			})
			for _, id := range due {
				id := id
				refreshes.Add(1)
				go func() {
					defer refreshes.Done()
					done, admitted := lifecycle.Default.Enter()
					if !admitted {
						return
					}
					defer done()
					_ = m.RefreshSubscription(id)
				}() // 各订阅独立刷新，不互相阻塞
			}
		case <-m.subStop:
			return
		}
	}
}

// TempPort 实现 TempPortDialer：为测速临时开节点 outbound + 本地端口。
func (m *Manager) TempPort(node NodeSpec, region string) (int, func(), error) {
	if err := m.SharedError(); err != nil {
		return 0, nil, err
	}
	if m.kernel == nil {
		return 0, nil, fmt.Errorf("内核未启用")
	}
	// 复用已存在的槽位端口
	slots, _ := m.pool.Views()
	for _, s := range slots {
		if s.NodeID == node.ID {
			if m.store.mu.shared != nil {
				port, err := m.ensureLocalSlotSpec(s, node)
				return port, nil, err
			}
			return s.Port, nil, nil
		}
	}
	return m.openProbeSlot(node)
}

// openProbeSlot leases an independent, process-local listener. It is safe to
// use while the application retargets a bound slot on another goroutine.
func (m *Manager) openProbeSlot(node NodeSpec) (int, func(), error) {
	// Each lease owns its slot; another probe of this node cannot remove it.
	tag := newID("probe")
	if m.store.mu.shared != nil {
		m.kernMu.Lock()
		port, err := m.freeLocalPort()
		if err != nil {
			m.kernMu.Unlock()
			return 0, nil, err
		}
		if err = m.kernel.AddSlot(tag, port, node); err != nil {
			m.kernMu.Unlock()
			return 0, nil, err
		}
		m.kernMu.Unlock()
		var once sync.Once
		return port, func() {
			once.Do(func() {
				m.kernMu.Lock()
				defer m.kernMu.Unlock()
				_ = m.kernel.RemoveSlot(tag)
			})
		}, nil
	}
	port, err := m.pool.allocProbePort()
	if err != nil {
		return 0, nil, err
	}
	if err := m.kernel.AddSlot(tag, port, node); err != nil {
		m.pool.releaseProbePort(port)
		return 0, nil, err
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = m.kernel.RemoveSlot(tag)
			m.pool.releaseProbePort(port)
		})
	}
	return port, release, nil
}

// ---- 事件流 ----

func (m *Manager) emit(kind, msg string) {
	m.evMu.Lock()
	defer m.evMu.Unlock()
	m.evNext++
	m.events = append(m.events, Event{ID: m.evNext, At: time.Now(), Kind: kind, Msg: RedactDiagnostic(msg)})
	if len(m.events) > 500 {
		m.events = m.events[len(m.events)-500:]
	}
}

// EventsSince 增量拉取事件（since 之后；since=0 全量）。
func (m *Manager) EventsSince(since int64) []Event {
	m.evMu.Lock()
	defer m.evMu.Unlock()
	var out []Event
	for _, e := range m.events {
		if e.ID > since {
			out = append(out, e)
		}
	}
	return out
}

// ---- 工具 ----

func indexNodes(nodes []Node) map[string]*Node {
	m := map[string]*Node{}
	for i := range nodes {
		m[nodes[i].ID] = &nodes[i]
	}
	return m
}

// shortHash 稳定短哈希（FNV-1a，hex 8 位）。
func shortHash(s string) string {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return fmt.Sprintf("%08x", h)
}

// sanitize 名称转安全 ID 片段。
func sanitize(s string) string {
	var b []rune
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b = append(b, r)
		case r >= 'A' && r <= 'Z':
			b = append(b, r+('a'-'A'))
		default:
			b = append(b, '_')
		}
	}
	out := string(b)
	if len(out) > 24 {
		out = out[:24]
	}
	if out == "" {
		out = "x"
	}
	return out
}

// Called under the shared pool/store lock. Cold starts, missing nodes, stale
// health, and subscription-backed pools keep the ordinary startup path.
func reusableManualPool(st *State, nodes map[string]*Node, now time.Time, interval time.Duration) bool {
	if st == nil || !st.Enabled || len(st.Subscriptions) != 0 || len(st.ManualNodes) == 0 || len(st.ManualNodes) != len(nodes) || len(st.Bindings) == 0 {
		return false
	}
	for _, spec := range st.ManualNodes {
		node := nodes[spec.ID]
		if node == nil || node.Source != "manual" || !node.Probed {
			return false
		}
	}
	fresh := false
	for _, slot := range st.Slots {
		if slot.NodeID == "" {
			continue
		}
		if nodes[slot.NodeID] == nil {
			return false
		}
		h := st.Health[slot.NodeID]
		if h == nil || h.CheckedAt.After(now) || now.Sub(h.CheckedAt) >= 2*interval {
			return false
		}
		if !h.Unhealthy && now.Sub(h.CheckedAt) < interval {
			fresh = true
		}
	}
	return fresh
}

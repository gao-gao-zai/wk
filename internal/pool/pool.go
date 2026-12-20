// Package pool 账号池：单一状态机（健康/冷却/熔断）+ 在途租约 + 三因子加权挑选 + state.json 持久化。
//
// 每个账号有三个正交的账号级状态维度，另有按模型拆分的上游限流窗口：
//  1. 健康维度（唯一权威）：禁用、常规冷却、熔断、鉴权隔离/恢复中的账号均不可选
//     - until：账号级即时冷却（CoolSoft / 旧版 CoolRateLimit / CoolHard）
//     - breakerUntil：连续失败（fails）累计触发熔断的指数退避截止
//  2. 并发维度：inFlight（在途租约，运行态）
//  3. 统计维度：successCount / errTotal（累计，供成功率权重）/ lastUsed / lastSuccess / lastErr
//
// modelCooldowns 只影响对应模型的 healthyForModel 判断；一个模型的 6004
// 不会让同一账号的其他模型停止服务。
//
// 挑选策略：healthy 账号中按三因子权重（credits 占比 ×10 + 闲置补偿 + 成功率 ×3）取 Top5，
// 再在 Top5 内按同一三因子权重加权随机（credits 只是权重的一个因子，不单独决定短名单）。
package pool

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"workbuddy2api/internal/accountpolicy"

	"workbuddy2api/internal/auth"
)

// CoolKind 冷却类型。
type CoolKind int

const (
	CoolHard      CoolKind = iota // 余额不足 → 冷却到次日 04:00（等签到恢复）
	CoolSoft                      // 429 → 短冷却
	CoolRateLimit                 // 兼容旧状态的账号级明确限流；新请求使用 modelCooldowns
)

func (k CoolKind) String() string {
	switch k {
	case CoolHard:
		return "hard_credit"
	case CoolSoft:
		return "soft_rate"
	case CoolRateLimit:
		return "rate_limit"
	}
	return "unknown"
}

// ModelCooldownStatus 单个模型的上游限流状态（脱敏）。
type ModelCooldownStatus struct {
	Until        time.Time `json:"until"`
	RemainingSec int64     `json:"remaining_sec"`
	Reason       string    `json:"reason,omitempty"`
}

// Status 单个账号对外暴露的状态（脱敏）。
type Status struct {
	Scheduling          accountpolicy.Scheduling `json:"-"`
	Label               string                   `json:"-"`
	PolicyRevision      string                   `json:"-"`
	DisableCause        string                   `json:"-"`
	UnknownCharges      int                      `json:"unknown_charges,omitempty"`
	HasRefresh          bool                     `json:"-"`
	Unattached          bool                     `json:"-"` // shared credential is unavailable to this member
	PendingGroups       []string                 `json:"-"`
	Deleting            bool                     `json:"deletion_pending,omitempty"`
	UID                 string                   `json:"uid"`
	Nickname            string                   `json:"nickname,omitempty"`
	Region              string                   `json:"region"`
	Credits             int64                    `json:"credits"`
	EstimatedSpent      float64                  `json:"estimated_spent"`
	EffectiveCredits    float64                  `json:"effective_credits"`
	CapacitySize        int64                    `json:"capacity_size,omitempty"`
	CapacityRemain      int64                    `json:"capacity_remain,omitempty"`
	CapacityUsed        int64                    `json:"capacity_used,omitempty"`
	CycleCapacitySize   int64                    `json:"cycle_capacity_size,omitempty"`
	CycleCapacityRemain int64                    `json:"cycle_capacity_remain,omitempty"`
	CycleCapacityUsed   int64                    `json:"cycle_capacity_used,omitempty"`
	CreditUpdatedAt     int64                    `json:"credit_updated_at,omitempty"`
	// TokenExpiresAt 是 access token 到期时间（Unix 秒，0 = 未知）。只读观测字段，
	// 供控制台提示凭证即将失效；不参与选号。
	TokenExpiresAt  int64                          `json:"token_expires_at,omitempty"`
	Cooling         bool                           `json:"cooling"`
	CoolKind        string                         `json:"cool_kind,omitempty"`
	CoolRemaining   int64                          `json:"cool_remaining_sec,omitempty"`
	Until           time.Time                      `json:"until,omitempty"`
	AuthUntil       time.Time                      `json:"auth_until,omitempty"` // 独立于余额/限流的鉴权隔离
	Reason          string                         `json:"reason,omitempty"`
	Disabled        bool                           `json:"disabled"`
	ModelCooldowns  map[string]ModelCooldownStatus `json:"model_cooldowns,omitempty"`
	SuccessCount    int64                          `json:"success_count,omitempty"`
	ErrTotal        int64                          `json:"err_total,omitempty"`
	RiskStrikes     int                            `json:"risk_strikes,omitempty"`
	LastSuccessTime time.Time                      `json:"last_success,omitempty"`
	LastErrTime     time.Time                      `json:"last_err,omitempty"`

	// 运行态（不持久化）：在途请求数 + 熔断器状态。
	InFlight     int       `json:"in_flight"`
	BreakerFails int       `json:"breaker_fails"`
	BreakerUntil time.Time `json:"breaker_until,omitempty"`
}

// CreditDetail is the aggregate credit snapshot returned by the upstream
// billing meter. Credits remains the cycle-aware balance used for routing.
type CreditDetail struct {
	Remaining           int64
	CapacitySize        int64
	CapacityRemain      int64
	CapacityUsed        int64
	CycleCapacitySize   int64
	CycleCapacityRemain int64
	CycleCapacityUsed   int64
}

type entry struct {
	policy                 accountpolicy.Scheduling
	label                  string
	unknownCharges         int
	chargeRevision         uint64
	credentialGeneration   uint64
	disableCause           string
	pendingGroups          []string
	deleting               bool
	a                      *auth.Auth
	credits                int64
	capacitySize           int64
	capacityRemain         int64
	capacityUsed           int64
	cycleCapacitySize      int64
	cycleCapacityRemain    int64
	cycleCapacityUsed      int64
	creditUpdatedAt        time.Time
	successCount           int64     // 累计成功
	errTotal               int64     // 累计错误（供成功率权重 successRate = successCount/(successCount+errTotal)，不清零）
	lastErr                time.Time // 最近一次错误时间
	lastSuccess            time.Time // 最近一次成功时间
	coolKind               CoolKind
	confirmedExhaustion    bool      // only meaningful for an active hard cooldown
	until                  time.Time // 冷却截止（即时冷却：CoolSoft / CoolRateLimit / CoolHard）
	disabled               bool
	reason                 string
	modelCooldowns         map[string]modelCooldown
	lastUsed               time.Time // 最近被选中时刻（防并发撞号）
	firstAdmissionDeferred bool      // 已将一次首绑让给同在途档的高余额账号

	// breakerUntil / fails / retryCount 为熔断器运行态（不持久化）。
	// fails 是唯一的"连续失败"计数器：任何错误喂入，达到 breakerThreshold 触发熔断（指数退避），
	// 跨入口累计，成功/熔断/统一复活时清零（保留 retryCount 驱动退避指数）。
	breakerUntil time.Time // 熔断截止（指数退避）
	fails        int       // 连续失败计数（熔断用，唯一权威）
	retryCount   int       // 已熔断次数（指数退避的指数）

	// riskStrikes 11140 风控连续计数（持久化）。与 fails 分开：fails 是"连续
	// 失败"（任何错误），风控计数是"疑似被标记"的专项信号，阈值与恢复语义
	// 独立（NoteSuccess 同时清两者）。持久化是为了重启不清零——被标记的号
	// 重启后依旧被标记，计数不应归零重来。
	riskStrikes int `json:"-"`
	// 鉴权隔离截止持久化；恢复任务标识与进行中状态只存在于当前进程。
	authUntil      time.Time
	authRecoveryID uint64
	authRecovering bool

	// spent 影子扣减累计（运行态，不持久化）：请求成功结束时按上游
	// usage.credit（或费率估算）累计，weightOf 里从 credits 里减去后再
	// 参与比例——消耗领先的号权重自动下降，组内余额收敛到同一水平。
	// 对账（SetCreditDetail/SetCredits 拿到真实快照）时清零。
	spent float64

	// inFlight 单账号在途请求数（运行态，不持久化）。用 atomic 避免 Pick 热路径拿写锁。
	inFlight atomic.Int64
}

// modelCooldown 是模型级限流的内部/持久化表示。
// 模型限流不会修改 entry 的账号级 until/coolKind，避免一个模型的 6004
// 把同一账号提供的其他模型一起摘除。
type modelCooldown struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason,omitempty"`
}

const maxModelCooldownKeyRunes = 256

// normalizeModel 规范化用于路由和持久化的模型键。缺省模型（日志中的 "-"）
// 不建立模型级状态，避免无效请求污染状态表。
func normalizeModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" || model == "-" {
		return ""
	}
	runes := []rune(model)
	if len(runes) > maxModelCooldownKeyRunes {
		model = string(runes[:maxModelCooldownKeyRunes])
	}
	return model
}

// healthy 报告账号当前是否可选（未禁用、未处于任一冷却/熔断期）。
func (e *entry) healthy(now time.Time) bool {
	if e.disabled || e.policyBlock("") != "" {
		return false
	}
	if now.Before(e.authUntil) || e.authRecovering {
		return false
	}
	if !e.until.IsZero() && now.Before(e.until) {
		return false
	}
	if !e.breakerUntil.IsZero() && now.Before(e.breakerUntil) {
		return false
	}
	return true
}

// modelCooldownActive 报告指定模型是否处于模型级限流窗口。
func (e *entry) modelCooldownActive(model string, now time.Time) bool {
	model = normalizeModel(model)
	if model == "" {
		return false
	}
	c, ok := e.modelCooldowns[model]
	return ok && !c.Until.IsZero() && now.Before(c.Until)
}

// healthyForModel 报告账号对指定模型是否可选。账号级状态和模型级状态
// 必须同时通过；其他模型的限流不会影响本次请求。
func (e *entry) healthyForModel(model string, now time.Time) bool {
	return e.healthy(now) && !e.modelCooldownActive(model, now) && e.policyBlock(model) == ""
}

// expiry 返回账号当前仍在生效的最近冷却/熔断截止时间（两个截止取较早者）；不在冷却期返回零值。
// 供全冷却兜底选取"最早到期"账号用。
func (e *entry) expiry(now time.Time) time.Time {
	var t time.Time
	if !e.until.IsZero() && now.Before(e.until) {
		t = e.until
	}
	if !e.breakerUntil.IsZero() && now.Before(e.breakerUntil) {
		if t.IsZero() || e.breakerUntil.Before(t) {
			t = e.breakerUntil
		}
	}
	return t
}

// expiryForModel 返回指定模型相关的最近到期时间，供模型级兜底选择使用。
func (e *entry) expiryForModel(model string, now time.Time) time.Time {
	t := e.expiry(now)
	model = normalizeModel(model)
	if model != "" {
		if c, ok := e.modelCooldowns[model]; ok && !c.Until.IsZero() && now.Before(c.Until) {
			if t.IsZero() || c.Until.Before(t) {
				t = c.Until
			}
		}
	}
	return t
}

// fallbackKind 报告兜底账号属于哪一类冷却（soft：即时软冷却；breaker：熔断期）。
// 只对参与兜底的账号调用（CoolHard 已被 pickEarliestExpiryLocked 排除）。判定口径：
// 若熔断截止是当前生效的最近截止（含"仅有熔断无软冷却"），记为 breaker；否则记为 soft。
func (e *entry) fallbackKind(now time.Time) string {
	if !e.breakerUntil.IsZero() && now.Before(e.breakerUntil) {
		if e.until.IsZero() || !now.Before(e.until) || e.breakerUntil.Before(e.until) {
			return "breaker"
		}
	}
	return "soft"
}

// stateAccount 单个账号的持久化状态（JSON tag 全小写下划线，向后兼容：缺字段零值）。
type stateAccount struct {
	Scheduling          *accountpolicy.Scheduling `json:"scheduling,omitempty"`
	Label               string                    `json:"label,omitempty"`
	UnknownCharges      int                       `json:"unknown_charges,omitempty"`
	ReservedSpent       float64                   `json:"reserved_spent,omitempty"`
	ChargeRevision      uint64                    `json:"charge_revision,omitempty"`
	DisableCause        string                    `json:"disable_cause,omitempty"`
	PendingGroups       []string                  `json:"pending_groups,omitempty"`
	Deleting            bool                      `json:"deletion_pending,omitempty"`
	Credits             int64                     `json:"credits"`
	CapacitySize        int64                     `json:"capacity_size,omitempty"`
	CapacityRemain      int64                     `json:"capacity_remain,omitempty"`
	CapacityUsed        int64                     `json:"capacity_used,omitempty"`
	CycleCapacitySize   int64                     `json:"cycle_capacity_size,omitempty"`
	CycleCapacityRemain int64                     `json:"cycle_capacity_remain,omitempty"`
	CycleCapacityUsed   int64                     `json:"cycle_capacity_used,omitempty"`
	CreditUpdatedAt     time.Time                 `json:"credit_updated_at,omitempty"`
	Disabled            bool                      `json:"disabled"`
	Reason              string                    `json:"reason,omitempty"`
	Until               time.Time                 `json:"until,omitempty"`
	CoolKind            CoolKind                  `json:"cool_kind"`
	ConfirmedExhaustion bool                      `json:"confirmed_exhaustion,omitempty"`
	ModelCooldowns      map[string]modelCooldown  `json:"model_cooldowns,omitempty"`
	SuccessCount        int64                     `json:"success_count,omitempty"`
	// err_total 累计错误计数。旧版 err_count（连续错误）仍可读：加载时映射到 err_total，
	// 仅作一次性迁移，不再回写 err_count。
	ErrTotal    int64     `json:"err_total,omitempty"`
	ErrCount    int       `json:"err_count,omitempty"` // 兼容旧文件的迁移源，仅读取
	LastSuccess time.Time `json:"last_success,omitempty"`
	LastErr     time.Time `json:"last_err,omitempty"`
	// RiskStrikes 11140 风控连续计数。达到 pool 的 riskDisableThreshold
	// 时账号已被 Disable（disabled=true 配 reason），计数本身保留作观测。
	RiskStrikes int       `json:"risk_strikes,omitempty"`
	AuthUntil   time.Time `json:"auth_until,omitempty"`
}

// stateFile 持久化格式。
type stateFile struct {
	Accounts map[string]stateAccount `json:"accounts"`
}

// StatePersister 池状态的数据库持久化契约（statestore.Store 满足；单测注入
// fake）。与本地 state.json 文件模式并存：注入后落盘切到增量写库（只写
// 变更过的账号行），文件模式保留为回退形态。
type StatePersister interface {
	// UpsertPoolAccounts 单事务批量写入账号状态行（uid → JSON blob）。
	UpsertPoolAccounts(rows map[string][]byte) error
	// DeletePoolAccounts 单事务删除给定账号的状态行。
	DeletePoolAccounts(uids []string) error
	// LoadPoolAccounts 全量读取账号状态行（仅启动时调用）。
	LoadPoolAccounts() (map[string][]byte, error)
}

// dirtyOp 单账号的待写操作（增量脏跟踪）。version 是标记时的内存版本号：
// flush 事务期间该账号又被改动（版本变了）则本轮不清除，下轮重写。
type dirtyOp struct {
	op      uint32 // 0 = upsert, 1 = delete
	version uint64
}

// flushInterval 后台落盘周期。
var flushInterval = 5 * time.Second

// persistLogEvery 连续落盘失败每 N 次打一条提醒（flusher 5s 一把 ≈ 1 分钟一次），
// 避免磁盘持续满/权限丢失时日志刷屏。
const persistLogEvery = 12

// snapshot 池状态快照（Redis 镜像用）。与本地 state.json 同源（stateFile），
// 额外带 savedAt 时间戳供"择新恢复"（比较本地与 Redis 快照的新旧）。
type snapshot struct {
	stateFile
	SavedAt time.Time `json:"saved_at"`
}

// Pool 账号池。
type Pool struct {
	displayReads          displayReads
	mu                    poolMutex
	byUID                 map[string]*entry
	stateFp               string
	lastPickAt            time.Time // monotonic tie-breaker for coarse system clocks
	lastFirstAdmissionUID string

	// 落盘脏标记（双模式）：
	//   - 文件模式（persister == nil）：dirty（任意变更）触发全量重写 state.json。
	//   - DB 模式（persister != nil）：dirtySet 按 uid 记增量操作 + 版本号，
	//     flush 时只写变更过的账号行；dirty 仍同步置位（DB 崩溃回退文件模式
	//     时全量兜底）。
	dirty                atomic.Bool        // 内存有变更待落盘（文件模式主标记）
	dirtySet             map[string]dirtyOp // uid → 待写操作（DB 模式；受 p.mu 保护）
	versionC             uint64             // 全局版本计数器（受 p.mu 保护；dirtyOp.version 的来源）
	persister            StatePersister     // DB 后端；nil = 文件模式
	shared               atomic.Pointer[sharedPool]
	flushStop, flushDone chan struct{}
	stopFlusher          sync.Once
	// dbFreshAt DB 最后成功写入的时间（loadFromPersister 记录）。Redis
	// 择新比较用：DB 模式下 state.json 不再更新，mtime 恒旧，比较基准
	// 必须换成 DB 的新鲜度，否则旧的 Redis 快照会被误采用。零值 = 未记录
	//（退回 mtime 比较，与文件模式一致）。
	dbFreshAt time.Time

	// store 池状态快照镜像（redisstore.Store）；nil = 无需镜像（未配置 Redis / Noop 之外也可能 nil）。
	// SaveState/LoadState 经它接线，与本地 state.json 并存作启动恢复备份。
	store StoreSnapshotter

	// 熔断器调优（SetBreaker 注入；默认值见 defaultBreaker*）。
	breakerThreshold   int
	breakerCooldown    time.Duration
	breakerCooldownMax time.Duration

	// riskDisableThreshold 11140 风控连续计数达到该值自动 Disable（默认
	// defaultRiskDisableThreshold；SetRiskThreshold 注入测试用）。
	riskDisableThreshold int

	// 三因子加权调优（SetWeights 注入；默认值见 defaultIdle*）。
	idleWeightPerHour float64
	idleWeightMax     float64

	// maxInFlight 单账号最大在途请求数；0 = 不限（租约关闭）。
	maxInFlight  int
	waiters      map[string][]*slotWaiter
	totalWaiters int
	admission    AdmissionConfig
	routeLeases  map[string]map[string]*routeLease
	leaseCount   int
	serviceTimes map[string]time.Duration
	queueTurns   map[string]*queueTurn

	// randInt64N 仅供测试注入确定性随机源；nil 时用 math/rand/v2 全局源。
	// 生产代码不应设置此字段。
	randInt64N func(n int64) int64

	// persistFails 本地 state.json 连续落盘失败计数（仅 persistSnapshot 在
	// persistMu 下读写，无需 atomic）。用于落盘失败的日志节流：首败/每 N 次
	// 提醒/恢复各打一条，避免磁盘满时刷屏。
	persistFails int

	// persistMu 串行化落盘的快照→序列化→写盘→镜像整段流程，与 p.mu 正交。
	// 见 persistSnapshot：持 p.mu 做 JSON 序列化（46 账号实测 ~150µs）与
	// 磁盘 I/O（慢盘毫秒级）会每 5s 阻塞全部 Pick/Release/NoteSuccess 一次，
	// 延迟毛刺正落在 p99 上。persistMu 在快照**之前**获取，保证快照顺序与
	// 写盘顺序一致——先取的旧快照不可能后写覆盖新快照。
	persistMu sync.Mutex
}

// defaultBreaker* 熔断器默认参数（FreeBuff2API 参考口径）。
const (
	defaultBreakerThreshold   = 3
	defaultBreakerCooldown    = 30 * time.Minute
	defaultBreakerCooldownMax = 6 * time.Hour
)

// defaultRiskDisableThreshold 11140 风控连续计数达到该值自动禁用。
// 3 的依据：健康号的偶发内容审核触发（同 body 换号即成功）最多贡献 1 次，
// 且会被 NoteSuccess 清零；被标记的号对任何内容都失败，计数只涨不跌。
// 阈值取 3 = 过滤偶发噪声后最快出局，与熔断器默认阈值同口径。
const defaultRiskDisableThreshold = 3

// StoreSnapshotter 池状态快照镜像的最小接口（redisstore.Store 满足；Noop 空实现安全）。
// 与本地 state.json 并存，作启动恢复备份：快照比本地新才采用，否则本地优先。
type StoreSnapshotter interface {
	SaveState(data []byte)
	LoadState() ([]byte, bool)
}

// defaultIdle* 闲置补偿默认参数（claude-api selectWeightedRandom 参考口径）。
const (
	defaultIdleWeightPerHour = 0.5
	defaultIdleWeightMax     = 5.0
)

// New 构建池；stateFp 非空时尝试加载旧状态，并启动后台周期性落盘 goroutine。
// New 构建池；stateFp 非空时尝试加载旧状态，并启动后台周期性落盘 goroutine。
// 可变参注入 DB 后端（照 metricsstore.Open(retention ...Retention) 先例，
// 现有 New(fp) 调用点不改一行）。注入时恢复顺序：本地 state.json 加载后
// 立即用 DB 行覆盖（DB 是更持久的源）。生产路径 main 用 SetStatePersister
// 在 Redis 择新之后注入，见其注释。
func New(stateFp string, persister ...StatePersister) *Pool {
	p := &Pool{
		byUID:                map[string]*entry{},
		stateFp:              stateFp,
		dirtySet:             map[string]dirtyOp{},
		breakerThreshold:     defaultBreakerThreshold,
		breakerCooldown:      defaultBreakerCooldown,
		riskDisableThreshold: defaultRiskDisableThreshold,
		breakerCooldownMax:   defaultBreakerCooldownMax,
		idleWeightPerHour:    defaultIdleWeightPerHour,
		idleWeightMax:        defaultIdleWeightMax,
	}
	p.mu.pool = p
	if len(persister) > 0 && persister[0] != nil {
		p.persister = persister[0]
	}
	if stateFp != "" {
		p.load()
		if p.persister != nil {
			p.loadFromPersister()
		}
		p.startFlusher()
	}
	return p
}

// PoolFreshnessChecker 可选的 DB 新鲜度探针（statestore.Store 满足）。
// RestoreFromSnapshot 用 DB 的最后写入时间代替 state.json 的 mtime 做
// 择新比较——DB 模式下本地文件不再更新，mtime 恒旧，会导致 Redis 快照
// （可能比 DB 旧）被误采用。
type PoolFreshnessChecker interface {
	MaxPoolUpdatedAt() (int64, error)
}

// SetStatePersister 注入/替换 DB 后端。必须在 RestoreFromSnapshot 之前
// 调用（main 的装配顺序：New → SetStatePersister → RestoreFromSnapshot
// → SyncToDir）：DB 先恢复成基础状态，Redis 快照只在比 DB 新时覆盖。
func (p *Pool) SetStatePersister(s StatePersister) {
	if p.SharedEnabled() {
		return
	}
	p.mu.Lock()
	p.persister = s
	p.mu.Unlock()
	if s != nil {
		p.loadFromPersister()
	}
}

// loadFromPersister DB 模式启动恢复：DB 行覆盖内存状态。
// 空库且本地 state.json 存在时一次性导入（文件保留，可回滚到旧版本）。
func (p *Pool) loadFromPersister() {
	s := p.persister
	if s == nil {
		return
	}
	rows, err := s.LoadPoolAccounts()
	if err != nil {
		log.Printf("pool: state.db 加载失败: %v（沿用本地/快照恢复的状态）", err)
		return
	}
	if len(rows) == 0 {
		p.importLegacyFile(s)
		return
	}
	applied := 0
	p.mu.Lock()
	for uid, raw := range rows {
		var sa stateAccount
		if json.Unmarshal(raw, &sa) != nil {
			log.Printf("pool: state.db 行损坏 uid=%s，跳过（该账号从 auths 重新入场，冷却态自愈）", uid)
			continue
		}
		p.applyAccountsLocked(map[string]stateAccount{uid: sa})
		applied++
	}
	p.mu.Unlock()
	log.Printf("pool: 恢复来源=state.db（%d 个账号）", applied)
	// 记录 DB 新鲜度供 Redis 择新比较（探针失败时退回文件 mtime）。
	if fc, ok := s.(PoolFreshnessChecker); ok {
		if ts, err := fc.MaxPoolUpdatedAt(); err == nil && ts > 0 {
			p.mu.Lock()
			p.dbFreshAt = time.Unix(ts, 0)
			p.mu.Unlock()
		}
	}
}

// importLegacyFile 空库时把本地 state.json 一次性导入 DB（文件原样保留）。
// 导入失败只打日志：DB 空着从 auths 重新入场，冷却态自愈，不算事故。
func (p *Pool) importLegacyFile(s StatePersister) {
	if p.stateFp == "" {
		return
	}
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return // 无旧文件：全新部署
	}
	var sf stateFile
	if json.Unmarshal(raw, &sf) != nil || len(sf.Accounts) == 0 {
		return
	}
	rows := make(map[string][]byte, len(sf.Accounts))
	for uid, sa := range sf.Accounts {
		if blob, err := json.Marshal(sa); err == nil {
			rows[uid] = blob
		}
	}
	if len(rows) == 0 {
		return
	}
	if err := s.UpsertPoolAccounts(rows); err != nil {
		log.Printf("pool: state.json 导入 state.db 失败: %v（空库继续，冷却态自愈）", err)
		return
	}
	log.Printf("pool: 已从 state.json 迁移 %d 个账号到 state.db（原文件保留，可回滚）", len(rows))
}

// SetBreaker 注入熔断器参数（main 从 config 解析后调用）。非正值保留原值（用默认）。
func (p *Pool) SetBreaker(threshold int, cooldown, cooldownMax time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if threshold > 0 {
		p.breakerThreshold = threshold
	}
	if cooldown > 0 {
		p.breakerCooldown = cooldown
	}
	if cooldownMax > 0 {
		p.breakerCooldownMax = cooldownMax
	}
}

// SetRiskThreshold 注入 11140 风控自动禁用阈值。非正值保留原值（用默认）。
func (p *Pool) SetRiskThreshold(threshold int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if threshold > 0 {
		p.riskDisableThreshold = threshold
	}
}

// SetWeights 注入三因子加权的闲置补偿参数。非正值保留原值（用默认）。
func (p *Pool) SetWeights(idlePerHour, idleMax float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if idlePerHour > 0 {
		p.idleWeightPerHour = idlePerHour
	}
	if idleMax > 0 {
		p.idleWeightMax = idleMax
	}
}

// SetMaxInFlight 注入单账号最大在途请求数；0 = 不限。负值保留原值。
func (p *Pool) SetMaxInFlight(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n >= 0 {
		p.maxInFlight = n
	}
}

// SetStore 注入池状态快照镜像（redisstore.Store）。nil 表示不镜像（纯本地恢复）。
// 必须在 SyncToDir 之前调用，使"择新恢复"发生在账号对齐之前。
func (p *Pool) SetStore(s StoreSnapshotter) {
	if p.SharedEnabled() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.store = s
}

// RestoreFromSnapshot 择新恢复：比较本地状态与 Redis 快照，采用较新者。
// 无快照、快照无 savedAt、或本地不存在/不可读时，都会被判定为"本地优先/跳过快照"，
// 同时打一条恢复来源日志。必须在 SyncToDir 之前调用（SyncToDir 只增删不入值）。
//
// "本地"的新鲜度基准：DB 模式（dbFreshAt 非零）用 DB 的最后写入时间，
// 文件模式用 state.json 的 mtime——DB 模式下本地文件不再更新，mtime 恒旧。
func (p *Pool) RestoreFromSnapshot() {
	if p.SharedEnabled() {
		return
	}
	store := p.store
	if store == nil || p.stateFp == "" {
		return
	}
	p.mu.RLock()
	dbFresh := p.dbFreshAt
	p.mu.RUnlock()
	localInfo, localErr := os.Stat(p.stateFp)
	// localFresh：择新比较用的"本地"时刻。DB 模式优先 DB 新鲜度；探针失败
	// 或文件模式退回 mtime。
	localFresh := time.Time{}
	if localErr == nil {
		localFresh = localInfo.ModTime()
	}
	if !dbFresh.IsZero() && dbFresh.After(localFresh) {
		localFresh = dbFresh
	}
	raw, ok := store.LoadState()
	if !ok {
		if localErr == nil || !dbFresh.IsZero() {
			log.Printf("pool: 恢复来源=本地状态（无 Redis 快照）")
		}
		return
	}
	var snap snapshot
	if json.Unmarshal(raw, &snap) != nil || snap.SavedAt.IsZero() {
		// 快照无 savedAt：无法比较新旧，本地优先。
		log.Printf("pool: 恢复来源=本地状态（Redis 快照无 saved_at）")
		return
	}
	adopt := !localFresh.After(snap.SavedAt)
	if !dbFresh.IsZero() {
		// Database updated_at is Unix seconds, while mirrors keep nanoseconds.
		// A mirror from early in the same second may precede a later committed
		// disable. Such ordering is unknowable in the legacy format: the durable
		// local state wins ties, and only an unambiguously newer second restores
		// a mirror. Do not require a schema change that old writers cannot keep.
		adopt = snap.SavedAt.Truncate(time.Second).After(localFresh)
	}
	if adopt {
		// 快照不早于本地 → 采用快照。
		p.mu.Lock()
		p.applySnapshotLocked(snap)
		p.markDirtyAllLocked() // 采用的快照写穿到 DB（全量标脏）
		p.mu.Unlock()
		p.dirty.Store(true)
		log.Printf("pool: 恢复来源=Redis 快照 (saved_at=%s)", snap.SavedAt.Format(time.RFC3339))
		return
	}
	log.Printf("pool: 恢复来源=本地状态（较新于 Redis 快照 %s）", snap.SavedAt.Format(time.RFC3339))
}

// Acquire 为账号占一个在途名额；false 表示该账号已达上限（或不存在）。
// 必须在成功 Pick 后调用；调用方负责 defer Release。
func (p *Pool) Acquire(uid string) bool {
	if p.SharedEnabled() {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	limit := p.maxInFlight
	if !ok || e.deleting || len(e.pendingGroups) > 0 {
		return false
	}
	if len(p.waiters[uid]) > 0 {
		return false
	}
	if limit <= 0 {
		// 不限：计数仍累加（供状态观测），但永不拒绝。
		e.inFlight.Add(1)
		return true
	}
	for {
		cur := e.inFlight.Load()
		if cur >= int64(limit) {
			return false
		}
		if e.inFlight.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// Release 释放一个在途名额。幂等减到 0 为止（防重复释放扣成负数）。
func (p *Pool) Release(uid string) {
	_ = p.ReleaseChecked(uid)
}

// ReleaseChecked confirms one actual local decrement. A shared lease requires
// its owner and fence and must go through ReleaseLease instead.
func (p *Pool) ReleaseChecked(uid string) error {
	if p.SharedEnabled() {
		return errNoLocalLease
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return errNoLocalLease
	}
	for {
		cur := e.inFlight.Load()
		if cur <= 0 {
			return errNoLocalLease
		}
		if e.inFlight.CompareAndSwap(cur, cur-1) {
			p.notifyWaiterLocked(uid)
			return nil
		}
	}
}

// SetRandomSource 仅供测试注入确定性随机源；生产代码不应调用。
// 注入源取 n∈[0,n) 后，pickWeighted 的抽签结果完全可预测。
func (p *Pool) SetRandomSource(fn func(n int64) int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.randInt64N = fn
}

// startFlusher 每 flushInterval 检查脏状态，有变更则落盘。
// DB 模式走增量（flushDirtySet），文件模式走全量（saveLocked）。
func (p *Pool) startFlusher() {
	interval := flushInterval // 在启动 goroutine 前同步读取，避免与测试对 flushInterval 的恢复写竞争
	p.flushStop, p.flushDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(p.flushDone)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-p.flushStop:
				return
			case <-t.C:
			}
			if p.SharedEnabled() {
				continue
			}
			p.mu.RLock()
			hasPersister := p.persister != nil
			hasDirty := len(p.dirtySet) > 0
			p.mu.RUnlock()
			if hasPersister {
				if hasDirty {
					p.flushDirtySet()
					p.mirrorSnapshotToRedis()
				}
				continue
			}
			p.mu.Lock()
			dirty := p.dirty.Swap(false)
			if dirty {
				p.saveLocked()
			} else {
				p.mu.Unlock()
			}
		}
	}()
}

// StopFlusher joins any in-progress periodic write. The owner must still
// FlushChecked after previously admitted work has finished.
func (p *Pool) StopFlusher() {
	p.stopFlusher.Do(func() {
		if p.flushStop != nil {
			close(p.flushStop)
			<-p.flushDone
		}
	})
}

// Flush 同步把内存状态落盘（幂等：无变更不写盘）。供进程退出前调用。
func (p *Pool) Flush() {
	if p.SharedEnabled() {
		_ = p.FlushWithError()
		return
	}
	p.mu.RLock()
	hasPersister := p.persister != nil
	p.mu.RUnlock()
	if hasPersister {
		p.flushDirtySet()
		return
	}
	p.mu.Lock()
	if p.dirty.Swap(false) {
		p.saveLocked() // 内部释放 p.mu 后再落盘
	} else {
		p.mu.Unlock()
	}
}

// FlushWithError is an administrative commit barrier. File mode writes a fresh
// snapshot even if a periodic flusher already consumed the dirty flag. Database
// mode serializes snapshot collection and commit, retaining later dirty versions.
func (p *Pool) FlushWithError() error {
	if p.SharedEnabled() {
		p.mu.Lock()
		p.mu.Unlock()
		return p.SharedError()
	}
	p.mu.RLock()
	hasPersister := p.persister != nil
	p.mu.RUnlock()
	if hasPersister {
		return p.flushDirtySet()
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	p.mu.Lock()
	sf := p.stateOverviewLocked()
	p.dirty.Store(false)
	p.mu.Unlock()
	err := p.persistSnapshot(sf)
	if err != nil {
		p.dirty.Store(true)
	}
	return err
}

// Add 加入账号；已存在则保留原状态、更新凭证（upsert 单账号，不影响其他账号）。
// 文件模式不置全量脏标记（历史语义：Add 不触发 state.json 落盘，新账号由
// SyncToDir/状态变更路径兜底）；DB 模式仍按行 upsert（新账号需要入库，
// 否则重启后不在池中）。
func (p *Pool) Add(a *auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upsertLocked(a, false)
	p.markDirtyUpLocked(a.UID)
}

// AddDisabled installs a new imported account without a routable interval.
// An existing account is never overwritten by an import.
func (p *Pool) AddDisabled(a *auth.Auth, reason string) bool {
	added, err := p.AddDisabledChecked(a, reason)
	return added && err == nil
}

// AddDisabledChecked reports failures from the shared authority after unlocking
// (which commits the transaction). If added is true and err is non-nil, the
// commit outcome is uncertain: callers must retain the quarantined credential.
// added=false with an error means no insertion was attempted.
func (p *Pool) AddDisabledChecked(a *auth.Auth, reason string) (added bool, err error) {
	return p.AddPending(a, reason, nil)
}

func (p *Pool) AddPending(a *auth.Auth, reason string, groups []string) (added bool, err error) {
	return p.AddPendingWithPolicy(a, reason, groups, accountpolicy.Scheduling{}, "")
}

// AddPendingWithPolicy installs imported policy and quarantine in one insertion.
func (p *Pool) AddPendingWithPolicy(a *auth.Auth, reason string, groups []string, policy accountpolicy.Scheduling, label string) (added bool, err error) {
	func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.SharedError() != nil {
			return
		}
		if _, exists := p.byUID[a.UID]; exists {
			return
		}
		a.BindPersistence()
		p.byUID[a.UID] = &entry{a: a, disabled: true, reason: reason, pendingGroups: append([]string(nil), groups...), policy: policy.Clone(), label: label}
		p.noteChangeLocked(a.UID)
		added = true
	}()
	if added && (len(groups) > 0 || policy.Custom() || label != "") && !p.SharedEnabled() {
		return true, p.FlushWithError()
	}
	return added, p.SharedError()
}

// SyncToDir 用最新扫描结果对齐池：新账号加入、消失的账号剔除（状态保留）。
// 剔除结果持久化（文件模式回写 state.json / DB 模式删行），避免已删账号在
// 下次启动时复活。
func (p *Pool) SyncToDir(auths []*auth.Auth) {
	p.mu.Lock()
	seen := make(map[string]bool, len(auths))
	for _, a := range auths {
		seen[a.UID] = true
		p.upsertLocked(a, true)
		p.markDirtyUpLocked(a.UID) // DB 模式：启动全量对齐（新账号入库；已存在行重写无害）
	}
	changed := false
	for uid := range p.byUID {
		if !seen[uid] && !p.byUID[uid].deleting {
			delete(p.byUID, uid)
			if p.lastFirstAdmissionUID == uid {
				p.lastFirstAdmissionUID = ""
			}
			p.forgetRouteLocked(uid)
			p.markDirtyDeleteLocked(uid)
			changed = true
		}
	}
	if changed {
		p.dirty.Store(true) // 文件模式：有剔除才全量重写（历史语义）
	}
	hasPersister := p.persister != nil // 仍持锁时读取（RLock 会死锁）
	if hasPersister {
		p.mu.Unlock()
		// DB 模式：增量写库（含删行），锁外执行（flushDirtySet 自管锁纪律），
		// 保持"对齐结果立刻持久化"的同步落盘要求。
		p.flushDirtySet()
	} else if changed {
		// 文件模式：保持旧语义——持锁调 saveLocked（内部释放 p.mu 后落盘）。
		p.saveLocked()
	} else {
		p.mu.Unlock()
	}
}

// upsertLocked 更新或插入单个账号；已存在则只换凭证、保留 credits/cooling 状态。
// 调用方必须已持有 p.mu；Add 与 SyncToDir 共用此 upsert 逻辑。
func (p *Pool) upsertLocked(a *auth.Auth, rescan bool) {
	a.BindPersistence()
	if e, ok := p.byUID[a.UID]; ok {
		if rescan && e.a != a && e.a.SamePersistence(a) {
			return // Directory rescans must preserve in-flight dispatch identity.
		}
		if e.a != a {
			e.authRecovering = false
			e.authRecoveryID++
		}
		e.a = a // 保留 credits/cooling 状态
		return
	}
	e := &entry{a: a, disabled: a.ImportDisabled}
	if a.ImportDisabled {
		e.reason = "imported; awaiting administrator enable"
	}
	p.byUID[a.UID] = e
}

// Pick 返回 healthy 中积分最高的账号；无可用返回 nil。
func (p *Pool) Pick() *auth.Auth {
	return p.PickForModelExcluding("", nil)
}

// PickExcluding 同上，但跳过 tried 中的 uid（请求级轮换）。
// 挑选策略：healthy 账号中按三因子权重取前 5 名，再在 Top5 内按同一权重加权随机抽签，
// 意图是打散热点，避免永远打同一个账号。
func (p *Pool) PickExcluding(tried map[string]bool) *auth.Auth {
	return p.PickForModelExcluding("", tried)
}

// PickForModel 按指定模型挑选账号。模型级限流只影响该模型，账号级状态仍对所有模型生效。
func (p *Pool) PickForModel(model string) *auth.Auth {
	return p.PickForModelExcluding(model, nil)
}

// PickForModelExcluding 同上，但跳过 tried 中的 uid（请求级轮换）。
func (p *Pool) PickForModelExcluding(model string, tried map[string]bool) *auth.Auth {
	return p.pickForModel(normalizeModel(model), tried)
}

// pick 保留给包内旧调用点，使用不带模型过滤的账号级选择。
func (p *Pool) pick(tried map[string]bool) *auth.Auth {
	return p.pickForModel("", tried)
}

// pickForModel 在 healthy 候选集中按三因子权重加权随机选出账号，并记录 lastUsed（防并发撞号）。
// 候选集是 top5 近似：先按三因子权重（weightOf）降序取前 5（credits 只是权重的一个因子，
// 闲置补偿与成功率同样决定谁进短名单），再在 top5 内做防撞号过滤。
// 并发防雪崩：跳过 lastUsed 距今 < minPickGap 的账号；Top5 全部刚被用过时扩展到
// 完整健康候选集，仍无可选账号才退回全局 LRU，迫使高并发请求发散。
// minPickGap=0（测试用）时过滤恒通过，退化为纯加权随机。
func (p *Pool) pickForModel(model string, tried map[string]bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pickForModelLocked(model, tried)
}

// PickAndAcquireForModel reserves the selected account before releasing the
// pool lock. Competing requests cannot consume its slot between Pick and Acquire.
// The caller must Release every non-nil result.
func (p *Pool) PickAndAcquireForModel(model string, tried map[string]bool) *auth.Auth {
	if p.SharedEnabled() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.pickForModelLocked(normalizeModel(model), tried)
	if a != nil {
		p.byUID[a.UID].inFlight.Add(1)
	}
	return a
}

// PickAndAcquireForModelAllow 同 PickAndAcquireForModel，但只在 allow 集合
// （uid -> true）内的账号里选。nil = 不过滤（全池）；显式空 map = 无可选
// 账号（返回 nil，不回落全池——分组语义）。
// 分组路由用：密钥绑定分组后，选号范围收窄到该分组的账号。
func (p *Pool) PickAndAcquireForModelAllow(model string, tried map[string]bool, allow map[string]bool) *auth.Auth {
	if p.SharedEnabled() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var a *auth.Auth
	if allow == nil {
		a = p.pickForModelLocked(normalizeModel(model), tried)
	} else {
		a = p.pickForModelAllowLocked(normalizeModel(model), tried, allow)
	}
	if a != nil {
		p.byUID[a.UID].inFlight.Add(1)
	}
	return a
}

// pickForModelAllowLocked 在 allow 集合内复用既有选择管线：把 allow 之外的
// uid 并进 tried 副本（pickForModelLocked 与 pickEarliestExpiryLocked 都
// 只认 tried），保证分组账号与全池账号走完全相同的三因子/防撞号/兜底规则。
func (p *Pool) pickForModelAllowLocked(model string, tried, allow map[string]bool) *auth.Auth {
	merged := make(map[string]bool, len(tried)+len(p.byUID))
	for uid := range tried {
		merged[uid] = true
	}
	for uid := range p.byUID {
		if !allow[uid] {
			merged[uid] = true
		}
	}
	return p.pickForModelLocked(model, merged)
}

func (p *Pool) pickForModelLocked(model string, tried map[string]bool) *auth.Auth {
	now := time.Now()

	var cands []*entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !e.healthyForModel(model, now) {
			continue
		}
		if p.inFlightFull(e) {
			continue // 在途占满：跳过（max=0 不限时不触发）
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		// 全冷却兜底：无 healthy 候选时，从冷却账号里选 until 最早到期的一个
		// （熔断/冷却共用 expiry 口径，取较早截止者）。禁用的账号永不参与兜底。
		return p.pickEarliestExpiryLocked(model, tried, now)
	}
	// top5 短名单按三因子权重降序截断（而非 credits 单纯降序）：否则闲置补偿 + 成功率
	// 根本进不了短名单决策，低 credits 但高成功率/久置的账号会永远排不进 top5。
	//
	// anchor 用**有效余额**（credits - spent，见 weightOf）：候选集里
	// 消耗领先者不再抬高归一化锚点。
	var maxCredits int64
	for _, e := range cands {
		eff := float64(e.credits) - e.spent
		if eff > float64(maxCredits) {
			maxCredits = int64(eff)
		}
	}
	// 权重只算一次：顶 5 截断要排序，若在 sort 比较器里现算 weightOf 会翻成 O(n log n) 次
	// 冗余浮点计算（46 账号约 500 次）。先做 O(n) 预计算，再按 (权重, uid) 排序；
	// 后面的加权抽签复用这份权重，不再按候选子集重算。
	ws := make([]accountpolicy.Candidate[*entry], len(cands))
	for i, e := range cands {
		ws[i] = accountpolicy.Candidate[*entry]{Value: e, ID: e.a.UID, LastUsed: e.lastUsed, Score: p.weightOf(e, maxCredits, now)}
	}
	e := accountpolicy.Choose(ws, now, minPickGap, p.randInt64N)
	p.markUsedLocked(e)
	return e.a
}

// markUsedLocked records a strictly increasing selection timestamp. Some
// platforms expose wall-clock time with millisecond resolution; without the
// tie-breaker, simultaneous picks would all look equally old and the LRU
// fallback would repeatedly choose the first UID.
func (p *Pool) markUsedLocked(e *entry) {
	usedAt := time.Now()
	if minPickGap > 0 && !p.lastPickAt.IsZero() && !usedAt.After(p.lastPickAt) {
		usedAt = p.lastPickAt.Add(time.Nanosecond)
	}
	p.lastPickAt = usedAt
	e.lastUsed = usedAt
}

// pickEarliestExpiryLocked 全冷却兜底：在非禁用的普通软冷却/熔断账号中选截止最早的一个。
// 分级：disabled 永不参与；CoolHard（余额耗尽，等签到的号）同样排除——调了必 402，浪费轮换并产生噪音日志；
// 账号级 CoolRateLimit 与当前模型的 modelCooldown 也排除——恢复前重试必然再次限流；
// CoolSoft 与熔断号允许参与（可能已恢复，失败成本仅一轮换）。
// 被 tried 排除、在途占满的账号同样跳过（维持请求级轮换 + 租约语义）。无任何可用返回 nil。
func (p *Pool) pickEarliestExpiryLocked(model string, tried map[string]bool, now time.Time) *auth.Auth {
	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if e.disabled || e.policyBlock(model) != "" {
			continue // 禁用的账号永不参与兜底
		}
		if now.Before(e.authUntil) || e.authRecovering {
			continue // 鉴权失败号不能通过全冷却兜底继续承接请求
		}
		if e.coolKind == CoolHard && !e.until.IsZero() && now.Before(e.until) {
			continue // 余额耗尽号（处于有效 hard 冷却期）不参与兜底：等签到恢复，调了必 402
		}
		if e.coolKind == CoolRateLimit && !e.until.IsZero() && now.Before(e.until) {
			continue // 上游明确限流号在 reset 前不可用，禁止兜底重试
		}
		if e.modelCooldownActive(model, now) {
			continue // 当前模型处于上游限流窗口，禁止对同一模型兜底重试
		}
		if p.inFlightFull(e) {
			continue
		}
		exp := e.expiryForModel(model, now)
		if exp.IsZero() {
			continue
		}
		if best == nil || exp.Before(best.expiryForModel(model, now)) {
			best = e
		}
	}
	if best == nil {
		return nil
	}
	log.Printf("pool: fallback_earliest_expiry uid=%s model=%s until=%s kind=%s", best.a.UID, model, best.expiryForModel(model, now).Format(time.RFC3339), best.fallbackKind(now))
	p.markUsedLocked(best)
	return best.a
}

// inFlightFull 报告账号是否已占满在途名额（max=0 不限 → 恒 false）。
// 调用方需已持 p.mu（读锁或写锁均可，本方法只读 p.maxInFlight）。
func (p *Pool) inFlightFull(e *entry) bool {
	if p.SharedError() != nil {
		return true
	}
	if len(p.waiters[e.a.UID]) > 0 {
		return true
	}
	if p.maxInFlight <= 0 {
		return false
	}
	return e.inFlight.Load() >= int64(p.maxInFlight)
}

// minPickGap 防并发撞号窗口：同一账号在该窗口内不重复被选中（除非 top5 全部刚被用过）。
// 生产默认 100ms；纯加权分布测试可临时置 0 关闭防撞号。
var minPickGap = 100 * time.Millisecond

// weightOf 计算单个账号的三因子权重。
//
// credits 因子用的是**有效余额** = 上次对账快照 - 影子扣减（spent）：
// 消耗领先的号有效余额下降、权重随之下降，负反馈让组内余额收敛到
// 同一水平（而不是快照最高的号被打到干枯才轮换）。
func (p *Pool) weightOf(e *entry, maxCredits int64, now time.Time) float64 {
	return e.policy.WeightFactor() * AccountWeight(float64(e.credits)-e.spent, float64(maxCredits), e.lastUsed, now, p.idleWeightPerHour, p.idleWeightMax, e.successCount, e.errTotal)
}

// AccountWeight is the shared WorkBuddy/Raccoon scheduling score. Each pool
// supplies balances in its own units and never compares across providers.
func AccountWeight(effective, maxCredits float64, lastUsed, now time.Time, idleWeightPerHour, idleWeightMax float64, successCount, errTotal int64) float64 {
	w := 1.0

	// 1. credits 比例 ×10（会计入 mid-credit 锚点，避免全员 0 时 credits 项为 0）。
	if maxCredits > 0 {

		if effective < 0 {
			// 烧穿的号钳 0：全员烧穿时 credits 项退化，选择回落到
			// idle + 成功率继续均匀轮换（真耗尽会走 402 hard 冷却）。
			effective = 0
		}
		w += effective / float64(maxCredits) * 10
	}

	// 2. 闲置补偿。
	if lastUsed.IsZero() {
		w += idleWeightMax // 从未使用 → 满分
	} else {
		hours := now.Sub(lastUsed).Hours()
		idleW := hours * idleWeightPerHour
		if idleW > idleWeightMax {
			idleW = idleWeightMax
		}
		if idleW < 0 {
			idleW = 0 // lastUsed 在未来（时钟回拨）时钳 0
		}
		w += idleW
	}

	// 3. 成功率 ×3。
	totalReq := successCount + errTotal
	if totalReq > 0 {
		w += float64(successCount) / float64(totalReq) * 3
	} else {
		w += 1.5 // 无请求记录 → 中性偏信任
	}
	return w
}

// noteChangeLocked 统一的变更通知（单账号）：文件模式置全量脏标记，
// DB 模式按 uid 记增量操作。调用方必须已持 p.mu。
func (p *Pool) noteChangeLocked(uid string) {
	p.dirty.Store(true)
	p.markDirtyUpLocked(uid)
}

// noteChangeAllLocked 统一的变更通知（全部账号）：DB 模式全量标脏。
// 调用方必须已持 p.mu。
func (p *Pool) noteChangeAllLocked() {
	p.dirty.Store(true)
	p.markDirtyAllLocked()
}

// SetCredits 更新账号余额（对账快照）：影子扣减随之清零——真实快照
// 已覆盖一切，影子账使命完成。
func (p *Pool) SetCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = credits
		e.chargeRevision++
		e.unknownCharges = 0
		e.creditUpdatedAt = time.Now()
		e.spent = 0
		p.noteChangeLocked(uid)
	}
}

// SpendCredits 影子扣减：请求成功结束后按上游 usage.credit（拿不到时
// 用费率估算）累计。weightOf 用有效余额（credits - spent）参与比例，
// 消耗领先的号权重自动下降 → 组内余额收敛到同一水平。
//
// 保留积分生效时同时持久化影子扣减，避免重启后误放行。
func (p *Pool) SpendCredits(uid string, amount float64) {
	if amount > 0 {
		p.RecordCharge(uid, amount, true)
	}
}

// EffectiveCredits 返回有效余额（对账快照 - 影子扣减），供观测/测试。
func (p *Pool) EffectiveCredits(uid string) (int64, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return 0, false
	}
	eff := float64(e.credits) - e.spent
	if eff < 0 {
		eff = 0
	}
	return int64(eff), true
}

// SetCreditDetail updates the latest upstream billing counters and applies the
// cycle-aware remaining balance to the existing routing/cooldown state.
func (p *Pool) SetCreditDetail(uid string, detail CreditDetail) {
	p.applyCreditDetail(uid, detail, nil)
}

func (p *Pool) applyCreditDetail(uid string, detail CreditDetail, guard *BalanceRead) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		if guard != nil && (guard.account != e.a || guard.revision != e.chargeRevision || guard.spent != e.spent || !guard.updated.Equal(e.creditUpdatedAt) || e.inFlight.Load() > 0 || e.deleting) {
			return false
		}
		e.chargeRevision++
		e.unknownCharges = 0
		e.capacitySize = detail.CapacitySize
		e.capacityRemain = detail.CapacityRemain
		e.capacityUsed = detail.CapacityUsed
		e.cycleCapacitySize = detail.CycleCapacitySize
		e.cycleCapacityRemain = detail.CycleCapacityRemain
		e.cycleCapacityUsed = detail.CycleCapacityUsed
		e.creditUpdatedAt = time.Now()
		e.spent = 0 // 对账清零影子账
		p.updateCreditsLocked(e, detail.Remaining)
		p.noteChangeLocked(uid)
		return true
	}
	return false
}

// Cooldown 冷却账号至 now+d（账号级即时冷却）。模型相关的限流请使用 CooldownModel。
func (p *Pool) Cooldown(uid string, kind CoolKind, d time.Duration, reason string) {
	p.CooldownUntil(uid, kind, time.Now().Add(d), reason)
}

// CooldownUntil 冷却账号到绝对时间点。
// CoolRateLimit 是兼容旧调用点的账号级明确限流状态：它不参与全冷却兜底，且不喂熔断器。
// 新的带模型请求应使用 CooldownModelUntil，将窗口隔离到具体模型。
func (p *Pool) CooldownUntil(uid string, kind CoolKind, until time.Time, reason string) {
	p.cooldownUntil(uid, kind, until, reason, false)
}

// ConfirmCreditExhaustion records provider evidence atomically with the
// existing penalty. A low balance estimate or a generic hard cooldown is
// insufficient to move requests that are already waiting on this account.
func (p *Pool) ConfirmCreditExhaustion(uid string) {
	p.cooldownUntil(uid, CoolHard, nextDay4AM(time.Now()), "余额不足", true)
}

func (p *Pool) cooldownUntil(uid string, kind CoolKind, until time.Time, reason string, confirmed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		// 并发响应可能携带不同 reset 时间，限流状态只允许延长，不允许被较早的响应缩短。
		if kind == CoolRateLimit && !e.until.IsZero() && e.until.After(until) && time.Now().Before(e.until) {
			until = e.until
		}
		// A late ambiguous error in the same hard-cooldown window cannot
		// erase stronger evidence, nor can it extend it to a new window.
		sameWindow := kind == CoolHard && e.coolKind == CoolHard && e.until.Unix() == until.Unix() && time.Now().Before(e.until)
		e.confirmedExhaustion = confirmed || sameWindow && e.confirmedExhaustion
		e.until = until
		e.coolKind = kind
		if kind == CoolHard {
			e.chargeRevision++
		}
		// Preserve the disable cause independently of the legacy last event text.
		if e.disabled && e.disableCause == "" {
			e.disableCause = e.reason
		}
		e.reason = reason
		if kind != CoolRateLimit {
			p.recordBreakerFailureLocked(e) // 普通冷却入口也是熔断器的失败信号
		}
		p.noteChangeLocked(uid)
	}
}

// CooldownModel 冷却指定账号的指定模型。模型级限流不会修改账号级冷却状态，
// 因此同一账号的其他模型仍可参与选号。
func (p *Pool) CooldownModel(uid, model string, d time.Duration, reason string) {
	p.CooldownModelUntil(uid, model, time.Now().Add(d), reason)
}

// CooldownModelUntil 将指定账号的指定模型冷却到绝对时间点。
// 并发响应只允许延长同一模型的截止时间，不会缩短已经观察到的上游 reset 窗口。
// 该状态不喂账号级熔断器：6004 是可预测的模型配额窗口，不代表账号或其他模型故障。
func (p *Pool) CooldownModelUntil(uid, model string, until time.Time, reason string) {
	model = normalizeModel(model)
	if model == "" {
		// 缺少模型时无法安全隔离限流范围，退回旧的账号级语义，避免继续重试未知目标。
		p.CooldownUntil(uid, CoolRateLimit, until, reason)
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	now := time.Now()
	if until.IsZero() || !now.Before(until) {
		if e.modelCooldowns != nil {
			if _, exists := e.modelCooldowns[model]; exists {
				delete(e.modelCooldowns, model)
				if len(e.modelCooldowns) == 0 {
					e.modelCooldowns = nil
				}
				p.noteChangeLocked(uid)
			}
		}
		return
	}
	if e.modelCooldowns == nil {
		e.modelCooldowns = make(map[string]modelCooldown)
	}
	if current, exists := e.modelCooldowns[model]; exists && current.Until.After(until) && now.Before(current.Until) {
		return
	}
	e.modelCooldowns[model] = modelCooldown{Until: until, Reason: reason}
	p.noteChangeLocked(uid)
}

// recordBreakerFailureLocked 累计一次熔断失败；达到阈值则按指数退避熔断。
// 熔断与冷却（until）解耦：冷却按错误类别给固定时长，熔断则对"反复失败"逐次加长封禁。
// 调用方必须已持有 p.mu。
func (p *Pool) recordBreakerFailureLocked(e *entry) {
	e.fails++
	if e.fails < p.breakerThreshold {
		return
	}
	d := accountpolicy.BreakerDelay(p.breakerCooldown, p.breakerCooldownMax, e.retryCount)
	// 触发熔断：重置失败计数供下一轮重新累计；retryCount 递增放大退避指数。
	e.fails = 0
	e.retryCount++
	e.breakerUntil = time.Now().Add(d)
}

// CooldownUntilTomorrow4AM 冷却到次日 04:00（本地时区）。
// 用于 ErrHardCredit 场景：积分耗尽账号等签到任务（09:00/21:00）恢复。
func (p *Pool) CooldownUntilTomorrow4AM(uid string, reason string) {
	now := time.Now()
	p.Cooldown(uid, CoolHard, nextDay4AM(now).Sub(now), reason)
}

// nextDay4AM 返回 now 所属日期的次日 04:00（与 now 同一时区）。
// time.Date 对日溢出自动进位（月末→下月 1 号、年末→下年 1 号），天然覆盖跨日/跨月/跨年。
func nextDay4AM(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day()+1, 4, 0, 0, 0, now.Location())
}

// Disable 永久禁用（session 死亡），需人工重登后手工恢复或文件替换。
func (p *Pool) Disable(uid, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		if e.deleting || e.disabled && (e.disableCause == "manual disabled" || e.reason == "manual disabled") && reason != "manual disabled" {
			return
		}
		e.disabled = true
		e.disableCause = reason
		e.reason = reason
		p.noteChangeLocked(uid)
	}
}

// Enable 手动恢复账号。清除禁用、账号级/模型级即时冷却和熔断运行态，让账号可以立即参与选号。
// 积分余额不在这里修改，后续请求或积分刷新会继续使用当前余额。
func (p *Pool) Enable(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	if e.deleting || len(e.pendingGroups) != 0 {
		return false
	}
	e.disabled = false
	e.disableCause = ""
	e.authUntil = time.Time{}
	e.authRecoveryID++
	e.authRecovering = false
	e.reason = ""
	e.until = time.Time{}
	e.coolKind = 0
	e.confirmedExhaustion = false
	e.modelCooldowns = nil
	e.fails = 0
	e.retryCount = 0
	e.breakerUntil = time.Time{}
	p.noteChangeLocked(uid)
	return true
}

// Remove 删除账号池中的账号。账号有在途请求时拒绝删除，避免请求结束时无法正确释放租约。
// 返回值依次表示是否找到账号、是否因在途请求而繁忙。
func (p *Pool) Remove(uid string) (removed, busy bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false
	}
	if e.inFlight.Load() > 0 {
		return false, true
	}
	delete(p.byUID, uid)
	if p.lastFirstAdmissionUID == uid {
		p.lastFirstAdmissionUID = ""
	}
	p.forgetRouteLocked(uid)
	p.dirty.Store(true)
	p.markDirtyDeleteLocked(uid) // DB 模式：删行
	return true, false
}

// ClearCooldown 手动清除账号级/模型级冷却与熔断，并把连续失败计数归零。
//
// 与 reviveCoolingLocked（签到自动解冻）的关键差异：签到只清冷却、**有意不动熔断**
// （签到仅证明 billing 通道健康，不证明 chat 通道健康）；而本方法是运维人工干预，
// 语义是"我确认这个账号现在没问题"，因此冷却、熔断、退避计数一并复位。
// 不动 disabled —— 那是 Enable 的职责。
// 返回 false 表示 uid 不在池中（调用方可据此回 404）。
func (p *Pool) ClearCooldown(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.authUntil = time.Time{}
	e.authRecoveryID++
	e.authRecovering = false
	e.until = time.Time{}
	e.coolKind = 0
	e.confirmedExhaustion = false
	e.modelCooldowns = nil
	e.breakerUntil = time.Time{}
	e.fails = 0
	e.retryCount = 0
	// 未禁用时 reason 就是冷却文案；已禁用时 reason 是禁用原因，不能清。
	if !e.disabled {
		e.reason = ""
	}
	p.noteChangeLocked(uid)
	return true
}

// SafeClearCooldown clears only the temporary account-level soft throttle.
// It preserves authentication isolation, balance exhaustion, explicit
// rate-limit windows, model cooldowns, breaker state and manual disablement.
func (p *Pool) SafeClearCooldown(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	if e.coolKind == CoolSoft && !e.until.IsZero() && time.Now().Before(e.until) {
		e.until = time.Time{}
		e.coolKind = 0
		if !e.disabled && !e.authRecovering && !time.Now().Before(e.authUntil) {
			e.reason = ""
		}
		p.noteChangeLocked(uid)
	}
	return true
}

// reviveCoolingLocked 只清冷却（until/coolKind/reason）并更新 credits，不动熔断器
// （fails/retryCount/breakerUntil）。签到解冻走这里：签到成功只证明余额恢复与
// billing 通道健康，不证明 chat 通道健康，熔断（连续 5xx 信号）不应被签到覆盖。
// 调用方必须已持有 p.mu。
func (p *Pool) reviveCoolingLocked(e *entry, credits int64) {
	e.credits = credits
	e.until = time.Time{}
	e.coolKind = 0
	e.confirmedExhaustion = false
	e.reason = ""
}

func (p *Pool) updateCreditsLocked(e *entry, credits int64) {
	e.credits = credits
	if credits > 0 && !e.disabled {
		// Billing refresh only proves that the account has credits. It must not
		// bypass an active upstream rate-limit window; only its reset deadline
		// (or an explicit manual Enable) may release that state.
		if e.coolKind == CoolRateLimit && !e.until.IsZero() && time.Now().Before(e.until) {
			return
		}
		p.reviveCoolingLocked(e, credits)
	}
}

// ReenableIfCredits 签到后解冻：仅当 remain > 0 且账号非禁用时，清冷却（余额恢复）。
// 注意：不碰熔断器——熔断到期（breakerUntil 过期）或下次 chat 成功（NoteSuccess）才恢复。
func (p *Pool) ReenableIfCredits(uid string, remain int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		p.updateCreditsLocked(e, remain)
		p.noteChangeLocked(uid)
	}
}

// NoteError 记录一次错误：喂入唯一的连续失败计数器 fails + 累计错误 errTotal。
// 达到 breakerThreshold 触发熔断（指数退避），连续失败语义整体并入熔断器（不再有独立的 err 冷却）。
func (p *Pool) NoteError(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.errTotal++
		e.lastErr = time.Now()
		p.recordBreakerFailureLocked(e)
		p.noteChangeLocked(uid)
	}
}

// NoteSuccess 成功请求累加成功计数、刷新 lastSuccess，并清空连续失败与熔断运行态。
// 二进制模型：清 fails + retryCount + breakerUntil；不碰 until/coolKind（那些是即时冷却，各自到期）。
// 风控计数一并清零：成功证明 chat 通道未被标记，此前的 11140 是内容误触发。
func (p *Pool) NoteSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.successCount++
		e.lastSuccess = time.Now()
		e.fails = 0
		e.retryCount = 0
		e.breakerUntil = time.Time{}
		e.riskStrikes = 0
		p.noteChangeLocked(uid)
	}
}

// NoteRiskStrike 记录一次 11140 风控拒绝：riskStrikes++ 并喂 errTotal（风控
// 拒绝也是真实失败，成功率权重应感知）。达到 riskDisableThreshold 自动 Disable——
// 被标记的号对任何内容都失败，冷却无意义（不自愈），禁用是唯一止损手段。
// 返回禁用后的 reason（未触发禁用返回空串），调用方据此打日志。
// 已禁用的账号再次喂入是幂等的（计数照涨，禁用状态不变）。
func (p *Pool) NoteRiskStrike(uid string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return ""
	}
	e.riskStrikes++
	e.errTotal++
	e.lastErr = time.Now()
	p.noteChangeLocked(uid)
	if e.riskStrikes >= p.riskDisableThreshold && !e.disabled {
		e.disabled = true
		e.reason = fmt.Sprintf("11140 risk flag (连续 %d 次, 连续阈值 %d)", e.riskStrikes, p.riskDisableThreshold)
		return e.reason
	}
	return ""
}

// Status 查询单账号状态。
func (p *Pool) Status(uid string) (Status, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return Status{}, false
	}
	return p.statusOf(uid, e), true
}

// AuthByUID 返回账号的完整凭证（给调度器/运维接口用）。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.a
	}
	return nil
}

// IsDisabled is a cheap eligibility check for background collection.
func (p *Pool) IsDisabled(uid string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e := p.byUID[uid]
	return e == nil || e.disabled
}

// AvailableUIDs 返回当前 healthy 且未占满在途名额的账号 UID 列表（按 UID 排序，稳定输出）。
// 供会话粘性路由（internal/session）做快路径命中校验 + 双段分配；无可用返回空切片。
func (p *Pool) AvailableUIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	uids := make([]string, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if !e.healthy(now) {
			continue
		}
		if p.inFlightFull(e) {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}

// PickByUID 若 uid 当前 healthy 且未占满在途名额，返回其凭证（记录 lastUsed 防撞号）；
// 否则返回 nil。供不带模型上下文的调用点使用。
func (p *Pool) PickByUID(uid string) *auth.Auth {
	return p.PickByUIDForModel(uid, "")
}

// PickByUIDForModel 按指定模型直取账号。账号级状态和该模型的限流状态
// 任一生效时都返回 nil，其他模型的限流不影响本次直取。
func (p *Pool) PickByUIDForModel(uid, model string) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pickByUIDForModelLocked(uid, normalizeModel(model))
}

// PickAndAcquireByUIDForModel atomically reserves a sticky account's slot.
func (p *Pool) PickAndAcquireByUIDForModel(uid, model string) *auth.Auth {
	if p.SharedEnabled() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.pickByUIDForModelLocked(uid, normalizeModel(model))
	if a != nil {
		p.byUID[a.UID].inFlight.Add(1)
	}
	return a
}

func (p *Pool) pickByUIDForModelLocked(uid, model string) *auth.Auth {
	e, ok := p.byUID[uid]
	if !ok {
		return nil
	}
	now := time.Now()
	if !e.healthyForModel(model, now) {
		return nil
	}
	if p.inFlightFull(e) {
		return nil
	}
	p.markUsedLocked(e)
	return e.a
}

// CountsDetailed 返回 total/healthy/cooling/disabled/inFlightFull 五类计数。
// cooling 含常规冷却（until）与熔断期（breakerUntil）。
// 注意：healthy 口径不含 inFlight 维度（是状态机权威判定，只看 disabled/until/breakerUntil）；
// inFlightFull 是 healthy 的子集——healthy 里已达在途上限的账号数，供 /status 透出满载度。
// 与 ServableNow 的区别见该函数注释。
func (p *Pool) CountsDetailed() (total, healthy, cooling, disabled, inFlightFull int) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, e := range p.byUID {
		total++
		switch {
		case e.disabled:
			disabled++
		case !e.healthy(now):
			cooling++
		default:
			healthy++
			if p.inFlightFull(e) {
				inFlightFull++
			}
		}
	}
	return total, healthy, cooling, disabled, inFlightFull
}

// ServableNow 报告池当前是否可服务：存在至少一个 healthy 且未占满在途名额的账号。
// 与 CountsDetailed 的 healthy 口径不同：healthy 只看 disabled/until/breakerUntil（状态机权威判定），
// 不看 inFlight；ServableNow 额外叠加在途维度，与 chat 的真实可达性（Pick 会跳过 inFlightFull 账号）对齐。
// 专供 /healthz 用，避免"全账号 healthy 但都占满"时探活误报 200 而 chat 返回 503 的口径裂缝。
func (p *Pool) ServableNow() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, e := range p.byUID {
		if e.healthy(now) && !p.inFlightFull(e) {
			return true
		}
	}
	return false
}

// UIDs 返回池中全部账号 uid（有序副本）。分组迁移等启动期批量操作用。
func (p *Pool) UIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		out = append(out, uid)
	}
	sort.Strings(out)
	return out
}

// List 返回所有账号状态（按 UID 排序，稳定输出）。
func (p *Pool) List() []Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	uids := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out := make([]Status, 0, len(uids))
	for _, uid := range uids {
		out = append(out, p.statusOf(uid, p.byUID[uid]))
	}
	return out
}

func (p *Pool) statusOf(uid string, e *entry) Status {
	return p.statusOfAt(uid, e, time.Now(), p.SharedEnabled())
}

func (p *Pool) statusOfAt(uid string, e *entry, now time.Time, shared bool) Status {
	credential := e.a.Snapshot()
	st := Status{
		DisableCause: e.disableCause, Scheduling: e.policy.Clone(), Label: e.label, PolicyRevision: e.policyRevision(uid), UnknownCharges: e.unknownCharges, HasRefresh: credential.RefreshToken != "", PendingGroups: append([]string(nil), e.pendingGroups...), Deleting: e.deleting,
		Unattached:          shared && credential.FilePath == "",
		UID:                 uid,
		Nickname:            credential.Nickname,
		Region:              e.a.Region(),
		Credits:             e.credits,
		EstimatedSpent:      e.spent,
		EffectiveCredits:    max(0, float64(e.credits)-e.spent),
		CapacitySize:        e.capacitySize,
		CapacityRemain:      e.capacityRemain,
		CapacityUsed:        e.capacityUsed,
		CycleCapacitySize:   e.cycleCapacitySize,
		CycleCapacityRemain: e.cycleCapacityRemain,
		CycleCapacityUsed:   e.cycleCapacityUsed,
		TokenExpiresAt:      credential.ExpiresAt,
		Cooling:             now.Before(e.until) || now.Before(e.breakerUntil) || now.Before(e.authUntil) || e.authRecovering,
		AuthUntil:           e.authUntil,
		Reason:              e.reason,
		Disabled:            e.disabled,
		SuccessCount:        e.successCount,
		ErrTotal:            e.errTotal,
		RiskStrikes:         e.riskStrikes,
		LastSuccessTime:     e.lastSuccess,
		LastErrTime:         e.lastErr,
		Until:               e.until,
		InFlight:            int(e.inFlight.Load()),
		BreakerFails:        e.fails,
		BreakerUntil:        e.breakerUntil,
	}
	if !e.creditUpdatedAt.IsZero() {
		st.CreditUpdatedAt = e.creditUpdatedAt.Unix()
	}
	if st.Cooling {
		// 冷却剩余秒数（向上取整，避免 0 显示为已到期）。
		st.CoolRemaining = int64(e.until.Sub(now).Seconds() + 0.999)
		if st.CoolRemaining < 0 {
			st.CoolRemaining = 0
		}
		st.CoolKind = e.coolKind.String()
	}
	if !e.disabled && (now.Before(e.authUntil) || e.authRecovering) {
		st.CoolKind = "auth"
		st.Reason = "401 authentication failed; awaiting credential recovery"
		if e.authUntil.After(st.Until) {
			st.Until = e.authUntil
		}
		st.CoolRemaining = int64(st.Until.Sub(now).Seconds() + 0.999)
		if st.CoolRemaining < 0 {
			st.CoolRemaining = 0
		}
	}
	for model, cooldown := range e.modelCooldowns {
		if cooldown.Until.IsZero() || !now.Before(cooldown.Until) {
			continue
		}
		remaining := cooldown.Until.Sub(now)
		remainingSec := int64((remaining + time.Second - 1) / time.Second)
		if remainingSec < 1 {
			remainingSec = 1
		}
		if st.ModelCooldowns == nil {
			st.ModelCooldowns = make(map[string]ModelCooldownStatus)
		}
		st.ModelCooldowns[model] = ModelCooldownStatus{
			Until:        cooldown.Until,
			RemainingSec: remainingSec,
			Reason:       cooldown.Reason,
		}
	}
	return st
}

// ---------------------------------------------------------------------------
// 持久化
// ---------------------------------------------------------------------------

func (p *Pool) load() {
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var sf stateFile
	if json.Unmarshal(raw, &sf) != nil {
		return
	}
	p.applyAccountsLocked(sf.Accounts)
}

// applyAccountsLocked 用持久化账号状态覆盖/插入 byUID（placeholder 凭证，Add 时换全）。
// 本地 load() 与 Redis 快照恢复共用；调用方必须已持有 p.mu。
func (p *Pool) applyAccountsLocked(accounts map[string]stateAccount) {
	for uid, s := range accounts {
		// err_total 优先；旧文件的 err_count（连续错误）作一次性迁移源映射进来（二者取较大者，
		// 尽最大可能保留历史观测信号——旧语义下 err_count 也真实发生过错误，不应丢）。
		errTotal := s.ErrTotal
		if int64(s.ErrCount) > errTotal {
			errTotal = int64(s.ErrCount)
		}
		p.byUID[uid] = &entry{
			a:            &auth.Auth{UID: uid}, // placeholder，Add 时会换成完整凭证
			credits:      s.Credits,
			disableCause: s.DisableCause, policy: loadPolicy(s.Scheduling), label: s.Label, unknownCharges: s.UnknownCharges, chargeRevision: s.ChargeRevision, spent: s.ReservedSpent, pendingGroups: s.PendingGroups, deleting: s.Deleting,
			capacitySize:        s.CapacitySize,
			capacityRemain:      s.CapacityRemain,
			capacityUsed:        s.CapacityUsed,
			cycleCapacitySize:   s.CycleCapacitySize,
			cycleCapacityRemain: s.CycleCapacityRemain,
			cycleCapacityUsed:   s.CycleCapacityUsed,
			creditUpdatedAt:     s.CreditUpdatedAt,
			disabled:            s.Disabled,
			reason:              s.Reason,
			until:               s.Until,
			coolKind:            s.CoolKind,
			confirmedExhaustion: s.ConfirmedExhaustion,
			modelCooldowns:      loadModelCooldowns(s.ModelCooldowns),
			successCount:        s.SuccessCount,
			errTotal:            errTotal,
			lastErr:             s.LastErr,
			lastSuccess:         s.LastSuccess,
			riskStrikes:         s.RiskStrikes,
			authUntil:           s.AuthUntil,
		}
	}
}

// loadModelCooldowns copies and normalizes persisted model cooldowns. Expired
// entries are discarded during load so a long-lived state file does not retain
// obsolete model names forever.
func loadModelCooldowns(saved map[string]modelCooldown) map[string]modelCooldown {
	return loadModelCooldownsAt(saved, time.Now())
}

func loadModelCooldownsAt(saved map[string]modelCooldown, now time.Time) map[string]modelCooldown {
	if len(saved) == 0 {
		return nil
	}
	loaded := make(map[string]modelCooldown, len(saved))
	for model, cooldown := range saved {
		model = normalizeModel(model)
		if model == "" || cooldown.Until.IsZero() || !now.Before(cooldown.Until) {
			continue
		}
		if current, exists := loaded[model]; !exists || cooldown.Until.After(current.Until) {
			loaded[model] = cooldown
		}
	}
	if len(loaded) == 0 {
		return nil
	}
	return loaded
}

// saveModelCooldowns copies only active model cooldowns into the persistent
// representation. Expired windows recover automatically and are omitted on
// the next flush.
func saveModelCooldowns(cooldowns map[string]modelCooldown) map[string]modelCooldown {
	if len(cooldowns) == 0 {
		return nil
	}
	now := time.Now()
	saved := make(map[string]modelCooldown, len(cooldowns))
	for model, cooldown := range cooldowns {
		model = normalizeModel(model)
		if model == "" || cooldown.Until.IsZero() || !now.Before(cooldown.Until) {
			continue
		}
		saved[model] = cooldown
	}
	if len(saved) == 0 {
		return nil
	}
	return saved
}

// applySnapshotLocked 用 Redis 快照覆盖内存状态（已在择新判定后采用）。调用方必须已持有 p.mu。
func (p *Pool) applySnapshotLocked(s snapshot) {
	p.byUID = map[string]*entry{}
	p.lastFirstAdmissionUID = ""
	p.applyAccountsLocked(s.Accounts)
}

// saveLocked 把内存状态落盘（本地 state.json + Redis 快照镜像）。
// 锁纪律：调用方持有 p.mu，本方法只做 O(n) 的内存快照（微秒级），
// 然后释放 p.mu 再做序列化/写盘/镜像（见 persistSnapshot）——磁盘 I/O
// 不能发生在池锁内，否则每 5s 的 flusher 会把所有选号请求卡一个磁盘延迟。
// 等待 persistMu 前释放池锁；取得持久化锁后再读取最新快照，保证写入顺序。
func (p *Pool) saveLocked() error {
	p.mu.Unlock()
	p.persistMu.Lock()
	p.mu.Lock()
	sf := p.stateOverviewLocked()
	p.dirty.Store(false)
	p.mu.Unlock()
	err := p.persistSnapshot(sf)
	if err != nil {
		p.dirty.Store(true)
	}
	p.persistMu.Unlock()
	return err
}

// persistSnapshot 序列化快照、写本地 state.json（临时文件 + rename 原子替换）、
// 同步镜像一份带 savedAt 的快照到 Redis（fire-and-forget）。
// 调用方必须已持有 persistMu 且**不再持有 p.mu**（写盘慢盘毫秒级，不能阻塞选号）。
// 落盘失败按 notePersistFail 节流打日志；stateFp 为空时跳过本地写（镜像仍执行）。
func (p *Pool) persistSnapshot(sf stateFile) error {
	if p.stateFp != "" {
		raw, err := json.MarshalIndent(sf, "", "  ")
		if err != nil {
			p.notePersistFail(err, false)
			return err
		}
		if dir := filepath.Dir(p.stateFp); dir != "" {
			_ = os.MkdirAll(dir, 0o755)
		}
		tmp := p.stateFp + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			p.notePersistFail(err, false)
			return err
		}
		if err := os.Rename(tmp, p.stateFp); err != nil {
			p.notePersistFail(err, false)
			return err
		}
		if p.persistFails > 0 {
			// 从连续失败中恢复：打一条恢复日志，避免"错误打完却无人知道已恢复"。
			log.Printf("pool: state.json 落盘恢复（此前连续失败 %d 次）", p.persistFails)
			p.persistFails = 0
		}
	}

	// 同步镜像一份快照到 Redis（fire-and-forget），与本地 state.json 并存作恢复备份。
	// 复用同一份 sf；savedAt 取当前时刻（镜像语义 = "此刻的状态"）。
	if p.store != nil {
		snapRaw, err := json.Marshal(snapshot{stateFile: sf, SavedAt: time.Now()})
		if err == nil {
			p.store.SaveState(snapRaw)
		}
	}
	return nil
}

// notePersistFail 记录一次落盘失败（state.json 或 state.db），并按节流规则
// 决定是否打日志：首败（状态成功→失败）打完整错误、每 persistLogEvery 次连续
// 失败打一条提醒、其余连续失败静默（flusher 5s 一把，磁盘持续满时不刷屏）。
// 恢复成功的日志由 saveLocked/flushDirtySet 在成功路径统一打。与 redisstore
// 三处异步写的"失败仅打日志、不向上抛"范式对齐，但落盘失败对运维是盲区，
// 故多一层节流（notification）。dbMode 由调用方传入（persistMu 下不便读
// p.persister——接口字段并发读写会 data race）。
func (p *Pool) notePersistFail(err error, dbMode bool) {
	target := "state.json"
	if dbMode {
		target = "state.db"
	}
	if p.persistFails == 0 {
		log.Printf("pool: %s 落盘失败: %v", target, err)
	} else if p.persistFails%persistLogEvery == 0 {
		log.Printf("pool: %s 连续落盘失败 %d 次: %v", target, p.persistFails, err)
	}
	p.persistFails++
}

// stateOverviewLocked 收集当前内存状态为 stateFile（供落盘 + 快照镜像复用）。调用方必须已持 p.mu。
func (p *Pool) stateOverviewLocked() stateFile {
	sf := stateFile{Accounts: map[string]stateAccount{}}
	for uid, e := range p.byUID {
		sf.Accounts[uid] = p.stateAccountOfLocked(e)
	}
	return sf
}

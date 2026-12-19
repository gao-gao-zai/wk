// Package session 会话粘性路由：同一会话（conversationId / metadata 键）尽量绑定同一账号。
//
// 设计参考 antigravityProxyGo internal/session（fast-path RLock / 双段分配 / TTL / 持久化），
// 但改为纯内存 + redisstore 异步镜像：
//   - 绑定查找、续期与更新在同一锁内完成，并使用版本号保护请求完成时的更新；
//   - 未命中/失效走写锁 re-check 后分配，避免同 key 并发重复分配（TOCTOU 防护）；
//   - 分配优先"空闲账号"（未绑定任何会话的可用号）哈希，其次全池哈希（双段策略）；
//   - LastActive 滚动续期，TTL 过期由后台 GC 或快路径惰性过期清理；
//   - 每次绑定变更 fire-and-forget 镜像到 redisstore（防重启丢粘性）。
package session

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"sort"
	"sync"
	"time"

	"workbuddy2api/internal/redisstore"
)

// defaultMaxEntries 绑定表容量上限。TTL 单独并不能把表大小封顶：在一个 TTL 窗口内
// 灌入大量互不相同的 key，每条都是"未过期"的，表会一直涨。
const defaultMaxEntries = 10000

// entry 单条会话绑定。
type entry = Binding[string]

// Config 路由依赖；Available 返回未占满在途的可用账号，Healthy 校验绑定时忽略暂时满载。
// 由 pool.AvailableUIDs 提供。Store 可为 redisstore.Noop（纯内存）。
type Config struct {
	// Authority enables synchronous cross-process binding ownership.
	Authority  SharedAuthority
	TTL        time.Duration
	GCInterval time.Duration
	Store      redisstore.Store
	Available  func() []string
	// Healthy ignores temporary capacity exhaustion. If nil, Available is used
	// for compatibility with callers that do not expose account health.
	Healthy func() []string
	// Salt 给会话键的 HMAC 加盐。没有盐时 hashIndex 是公开可算的，
	// 知道账号列表的人就能反推任意 key 会落到哪个 uid，从而抢占别人的会话槽位。
	// 每个部署生成一次并保持不变；换盐会让所有会话重新分配。
	Salt []byte
	// MaxEntries 绑定表上限；<=0 取 defaultMaxEntries。
	MaxEntries int
}

// Router 会话粘性路由器。
type Router struct {
	*BindingStore[string]
	cfg      Config
	gcMu     sync.Mutex
	gcClosed bool
	stop     chan struct{}
	gcDone   chan struct{}
}

// New 构建路由器。若 cfg.Store 为 nil 则用 Noop（纯内存）；cfg.Available 为 nil 视为空池。
// TTL/GCInterval 非正取默认（30m / 5m）——main 从 config 解析后传入，这里兜底。
func New(cfg Config) *Router {
	if cfg.Store == nil {
		cfg.Store = redisstore.Noop{}
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 30 * time.Minute
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = 5 * time.Minute
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultMaxEntries
	}
	if len(cfg.Salt) == 0 {
		// 没有配置盐时退化为不带密钥的 SHA-256：仍然把键归一化成定长，
		// 内存有界，但不提供抗预计算能力。main 会生成随机盐并告警。
		log.Printf("[session] sticky salt is empty; session keys are not keyed (set session_sticky.salt)")
	}
	bindings := NewBindingStore[string](BindingPolicy{TTL: cfg.TTL, MaxEntries: cfg.MaxEntries}, nil)
	if cfg.Authority == nil {
		bindings.onDelete = cfg.Store.DelBind
	}
	return &Router{BindingStore: bindings, cfg: cfg}
}

// normalizeKey 把客户端提供的会话键转成实际用作 map/redis key 的定长标识。
//
// 两个作用：
//  1. 定长——10MB 的 conversation_id 和 10 字节的一样只占 32 字节，客户端的
//     无界输入无法再直接放大内存；
//  2. 不可预测——HMAC 加盐后，知道账号列表也无法反推某个 key 会落到哪个 uid。
func (r *Router) normalizeKey(raw string) string {
	if raw == "" {
		return ""
	}
	mac := hmac.New(sha256.New, r.cfg.Salt)
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}

// evictLocked 在写入前保证表不超上限。调用方必须已持有写锁。
// 淘汰最久未活跃的条目（与 GC 的过期语义一致，只是提前触发）。
func (r *Router) evictLocked(key string, now time.Time) {
	_ = r.BindingStore.roomLocked(key, now)
}

// StartGC starts one collector. Its completion never requires gcMu.
func (r *Router) StartGC() {
	r.gcMu.Lock()
	defer r.gcMu.Unlock()
	if r.gcClosed || r.stop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	r.stop, r.gcDone = stop, done
	go func() {
		defer close(done)
		t := time.NewTicker(r.cfg.GCInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				r.gcOnce(now)
			}
		}
	}()
}

// StopGC waits for the current cycle and permits a later restart.
func (r *Router) StopGC() { r.stopGC(false) }

// StopGCAndWait permanently closes GC admission before the store is closed.
func (r *Router) StopGCAndWait() { r.stopGC(true) }

func (r *Router) stopGC(permanent bool) {
	r.gcMu.Lock()
	defer r.gcMu.Unlock()
	r.gcClosed = r.gcClosed || permanent
	if r.stop != nil {
		close(r.stop)
		<-r.gcDone
		r.stop, r.gcDone = nil, nil
	}
}

// LoadFromStore 启动时从 redisstore 恢复绑定（内存覆盖本地，读操作仅此处发生）。
// 已有本地绑定被保留——Redis 仅为恢复备份，本地一旦建立即为权威。
func (r *Router) LoadFromStore() {
	if r.cfg.Authority != nil {
		return
	}
	binds := r.cfg.Store.LoadBinds()
	if len(binds) == 0 {
		return
	}
	now := time.Now()
	r.mu.Lock()
	loaded := 0
	for key, uid := range binds {
		if _, exists := r.entries[key]; exists {
			continue
		}
		r.evictLocked(key, now)
		r.BindingStore.setLocked(key, uid, now)
		loaded++
	}
	r.mu.Unlock()
	if loaded > 0 {
		log.Printf("[session] 从 Redis 恢复 %d 条粘性会话绑定", loaded)
	}
}

// Resolve 返回会话 key 应绑定的账号 uid，ok=false 表示当前无可用账号。
// 命中且账号可用 → 滚动 lastActive 并直接返回；否则（lazy 异常情况）走重新分配。
//
// 边界归一化：key 在这里一次性转成定长 HMAC。内部（touch / gcOnce /
// LoadFromStore）拿到的都是已归一化的键，**不要**再归一化一次——对归一化结果
// 再做一次 HMAC 会得到另一个值，快路径写进去的键下次就查不到了，粘性会话会
// 在"看起来正常路由"的同时每请求重新分配。
// Lease identifies one generation of a binding. Completion of an older
// request must never replace or renew a newer generation.
type Lease struct {
	UID     string
	Version uint64
	Hash    string
}

func (r *Router) Resolve(key string) (string, bool) {
	e, ok := r.ResolveLease(key, nil, "")
	return e.UID, ok
}

// LookupLease reads an existing identity without allocation or renewal. It is
// used to carry legacy explicit bindings into the namespaced routing scheme;
// the caller must validate account health and authorization before reuse.
func (r *Router) LookupLease(raw string) (Lease, bool) {
	if r.cfg.Authority != nil {
		var out Lease
		var ok bool
		err := r.shared(func(local *Router) error { out, ok = local.LookupLease(raw); return nil })
		return out, ok && err == nil
	}
	key := r.normalizeKey(raw)
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[key]
	if !ok || expired(e, time.Now(), r.cfg.TTL) {
		return Lease{}, false
	}
	return Lease{e.Value, e.Version, key}, true
}

// ResolveLease keeps a healthy primary even when all its slots are occupied.
// allow is the request's authorization/model scope; preferred is a known
// prefix owner and is used only when creating a new binding.
func (r *Router) ResolveLease(raw string, allow map[string]bool, preferred string) (Lease, bool) {
	key := r.normalizeKey(raw)
	if key == "" {
		return Lease{}, false
	}
	healthyFn := r.cfg.Healthy
	if healthyFn == nil {
		healthyFn = r.cfg.Available
	}
	var healthyUIDs []string
	if healthyFn != nil {
		healthyUIDs = healthyFn()
	}
	return r.ResolveLeaseWithCandidates(raw, allow, preferred, healthyUIDs, r.availableSlice())
}

// ResolveLeaseWithCandidates accepts a model-aware snapshot supplied by the
// pool. Authorization filtering remains mandatory even for restored bindings.
func (r *Router) ResolveLeaseWithCandidates(raw string, allow map[string]bool, preferred string, healthyUIDs, availableUIDs []string) (Lease, bool) {
	if r.cfg.Authority != nil {
		out, ok, _ := r.ResolveLeaseWithCandidatesChecked(raw, allow, preferred, healthyUIDs, availableUIDs)
		return out, ok
	}
	out, ok, _ := r.resolveLeaseWithCandidates(context.Background(), raw, "", allow, preferred, healthyUIDs, availableUIDs, false)
	return out, ok
}

func (r *Router) resolveLeaseWithCandidates(ctx context.Context, raw, legacy string, allow map[string]bool, preferred string, healthyUIDs, availableUIDs []string, pinned bool) (Lease, bool, error) {
	key := r.normalizeKey(raw)
	if key == "" {
		return Lease{}, false, nil
	}
	healthy := map[string]bool{}
	for _, uid := range healthyUIDs {
		if allow == nil || allow[uid] {
			healthy[uid] = true
		}
	}
	if err := r.lockContext(ctx); err != nil {
		return Lease{}, false, err
	}
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	now := time.Now()
	e, exists := r.entries[key]
	live := exists && !expired(e, now, r.cfg.TTL)
	if live && healthy[e.Value] {
		r.BindingStore.touchCurrentLocked(key, e.Version, now)
		r.cfg.Store.SetBind(key, e.Value, r.cfg.TTL)
		return Lease{e.Value, e.Version, key}, true, nil
	}
	if len(healthy) == 0 {
		return Lease{}, false, nil
	}
	uid := preferred
	if legacy != "" && (!live || e.Value == "") {
		if prior, ok := r.entries[r.normalizeKey(legacy)]; ok && !expired(prior, now, r.cfg.TTL) && healthy[prior.Value] {
			uid = prior.Value
		}
	}
	if !healthy[uid] {
		if pinned {
			return Lease{}, false, nil
		}
		uids := make([]string, 0, len(healthy))
		for _, u := range availableUIDs {
			if healthy[u] {
				uids = append(uids, u)
			}
		}
		if len(uids) == 0 {
			for u := range healthy {
				uids = append(uids, u)
			}
			sort.Strings(uids)
		}
		bound := map[string]bool{}
		for _, e := range r.entries {
			if !expired(e, now, r.cfg.TTL) {
				bound[e.Value] = true
			}
		}
		var idle []string
		for _, u := range uids {
			if !bound[u] {
				idle = append(idle, u)
			}
		}
		if len(idle) != 0 {
			uids = idle
		}
		uid = uids[hashIndex(key, len(uids))]
	}
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	r.evictLocked(key, now)
	e = r.assignLocked(key, uid, now)
	return Lease{e.Value, e.Version, key}, true, nil
}

func (r *Router) assignLocked(key, uid string, now time.Time) entry {
	e := r.BindingStore.setLocked(key, uid, now)
	r.cfg.Store.SetBind(key, uid, r.cfg.TTL)
	return e
}

// Bind is an administrative/unconditional assignment. Request completion
// should use TouchIfCurrent or ReplaceIfCurrent instead.
func (r *Router) Bind(raw, uid string) {
	if r.cfg.Authority != nil {
		_ = r.shared(func(local *Router) error { local.Bind(raw, uid); return nil })
		return
	}
	key := r.normalizeKey(raw)
	if key == "" || uid == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evictLocked(key, time.Now())
	r.assignLocked(key, uid, time.Now())
}

func (r *Router) BindIfAbsent(raw, uid string) (Lease, bool) {
	if r.cfg.Authority != nil {
		var out Lease
		var ok bool
		err := r.shared(func(local *Router) error { out, ok = local.BindIfAbsent(raw, uid); return nil })
		return out, ok && err == nil
	}
	key := r.normalizeKey(raw)
	if key == "" || uid == "" {
		return Lease{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if e, ok := r.entries[key]; ok && !expired(e, now, r.cfg.TTL) {
		return Lease{e.Value, e.Version, key}, false
	}
	r.evictLocked(key, now)
	e := r.assignLocked(key, uid, now)
	return Lease{e.Value, e.Version, key}, true
}

func (r *Router) ReplaceIfCurrent(raw string, old Lease, uid string) (Lease, bool) {
	if r.cfg.Authority != nil {
		var out Lease
		var ok bool
		err := r.shared(func(local *Router) error { out, ok = local.ReplaceIfCurrent(raw, old, uid); return nil })
		return out, ok && err == nil
	}
	key := r.normalizeKey(raw)
	if key == "" || uid == "" {
		return Lease{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok || e.Value != old.UID {
		return Lease{}, false
	}
	e, ok = r.BindingStore.replaceCurrentLocked(key, old.Version, uid, time.Now())
	if !ok {
		return Lease{}, false
	}
	r.cfg.Store.SetBind(key, uid, r.cfg.TTL)
	return Lease{e.Value, e.Version, key}, true
}

func (r *Router) TouchIfCurrent(raw string, old Lease) bool {
	if r.cfg.Authority != nil {
		var ok bool
		err := r.shared(func(local *Router) error { ok = local.TouchIfCurrent(raw, old); return nil })
		return ok && err == nil
	}
	key := r.normalizeKey(raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok || e.Value != old.UID || !r.BindingStore.touchCurrentLocked(key, old.Version, time.Now()) {
		return false
	}
	r.cfg.Store.SetBind(key, e.Value, r.cfg.TTL)
	return true
}

func (r *Router) UnbindIfCurrent(raw string, old Lease) bool {
	if r.cfg.Authority != nil {
		var ok bool
		err := r.shared(func(local *Router) error { ok = local.UnbindIfCurrent(raw, old); return nil })
		return ok && err == nil
	}
	key := r.normalizeKey(raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok || e.Value != old.UID {
		return false
	}
	return r.BindingStore.removeCurrentLocked(key, old.Version)
}

func (r *Router) Unbind(raw string) bool {
	if r.cfg.Authority != nil {
		var ok bool
		err := r.shared(func(local *Router) error { ok = local.Unbind(raw); return nil })
		return ok && err == nil
	}
	key := r.normalizeKey(raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	_, found := r.entries[key]
	if found {
		r.BindingStore.deleteLocked(key)
	}
	return found
}

// Count 返回当前绑定数（供 /status 观测）。
func (r *Router) Count() int {
	if r.cfg.Authority != nil {
		var n int
		err := r.shared(func(local *Router) error { n = local.Count(); return nil })
		if err != nil {
			return 0
		}
		return n
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

// gcOnce 清理 TTL 过期的绑定，并镜像删除。
func (r *Router) gcOnce(now time.Time) int {
	if r.cfg.Authority != nil {
		var n int
		err := r.shared(func(local *Router) error { n = local.gcOnce(now); return nil })
		if err != nil {
			return 0
		}
		return n
	}
	r.mu.Lock()
	n := r.BindingStore.pruneLocked(now)
	r.mu.Unlock()
	return n
}

// availableSet 把 Available() 的有序列表转集合（快路径命中校验用）。
func (r *Router) availableSet() map[string]bool {
	uids := r.availableSlice()
	set := make(map[string]bool, len(uids))
	for _, u := range uids {
		set[u] = true
	}
	return set
}

// availableSlice 安全调用 Available（nil 函数视空池）。
func (r *Router) availableSlice() []string {
	if r.cfg.Available == nil {
		return nil
	}
	return r.cfg.Available()
}

func expired(e entry, now time.Time, ttl time.Duration) bool {
	return e.Expired(now, ttl)
}

// hashIndex FNV-1a 哈希取模（antigravity 双段分配的稳定散列）。
func hashIndex(key string, n int) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % uint32(n))
}

// ExtractKey 从请求体提取会话键；按优先级依次尝试，找不到返回空串（绝不失败）。
//  1. metadata.conversation_id
//  2. conversation_id
//  3. conversation（Responses API 的会话键）
//  4. prompt_cache_key（Responses API 的显式缓存分区键）
func ExtractKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return ""
	}
	return ExtractKeyFromValue(obj)
}

// ExtractKeyFromValue 是 ExtractKey 的免解码入口：调用方（server 层）在
// 请求入口已经做过一次全量 map 解码，传进来可省掉第二次解码。键的优先级
// 与 ExtractKey 完全一致。
func ExtractKeyFromValue(obj map[string]any) string {
	raw, _ := ExplicitIdentity(obj, nil)
	return raw
}

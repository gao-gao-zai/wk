package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
)

// poolMutex retains the existing pool state machine's critical sections. In
// overlap mode every section reads the same PostgreSQL authority;
// readers are exclusive too, because they must observe one coherent revision.
type poolMutex struct {
	local poolLocalMutex
	pool  *Pool
}

// Use one queue for ordinary and cancelable calls. Competing with a queued
// Mutex.Lock via repeated TryLock makes admissions lose to later releases.
// The permit serializes state access only, never the inference itself.
type poolLocalMutex struct {
	once   sync.Once
	permit *semaphore.Weighted
}

func (m *poolLocalMutex) lock(ctx context.Context) error {
	m.once.Do(func() { m.permit = semaphore.NewWeighted(1) })
	return m.permit.Acquire(ctx, 1)
}

func (m *poolLocalMutex) Lock()   { _ = m.lock(context.Background()) }
func (m *poolLocalMutex) Unlock() { m.permit.Release(1) }

func (m *poolMutex) Lock() {
	m.local.Lock()
	m.beginLocked()
}

func (m *poolMutex) lockLocalContext(ctx context.Context) error {
	return m.local.lock(ctx)
}

func (m *poolMutex) lockContext(ctx context.Context) error {
	if err := m.lockLocalContext(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		m.local.Unlock()
		return err
	}
	if m.pool != nil {
		if s := m.pool.shared.Load(); s != nil {
			if err := s.beginContext(m.pool, ctx); err != nil {
				m.local.Unlock()
				return err
			}
		}
	}
	return nil
}

func (m *poolMutex) lockForRoute(ctx context.Context, route RouteRequest) error {
	if (route.NoAlternatives || route.CreditReplacement) && ctx.Done() != nil {
		return m.lockContext(ctx)
	}
	m.Lock()
	return nil
}

func (m *poolMutex) beginLocked() {
	if m.pool != nil {
		if s := m.pool.shared.Load(); s != nil {
			s.begin(m.pool)
		}
	}
}
func (m *poolMutex) Unlock() {
	if m.pool != nil {
		if s := m.pool.shared.Load(); s != nil {
			s.finish(m.pool)
		}
	}
	m.local.Unlock()
}
func (m *poolMutex) RLock()   { m.Lock() }
func (m *poolMutex) RUnlock() { m.Unlock() }

type sharedFailure struct{ err error }
type sharedPool struct {
	reads          sharedReads
	firstAdmission chan struct{}
	// Set only by the isolated benchmark before either member runs.
	observe      func(phase string, elapsed time.Duration, bytes int)
	store        *coordination.Store
	owner        string
	alive        func(string) (bool, error)
	fault        atomic.Pointer[sharedFailure]
	tx           *coordination.Tx
	cancel       context.CancelFunc
	state        sharedState
	original     []byte
	baseline     sharedState
	observations observations
	reaped       bool
	hidden       map[string]*entry
}

// Lease is request-local. Only its owner may release it; the authoritative row
// also stores the route, so a caller cannot decrement another session's lease.
type Lease struct {
	ID, UID, Owner string
	Fence          uint64
}
type sharedLease struct {
	Lease
	Route  RouteRequest
	Routed bool
}
type sharedAccount struct {
	State stateAccount
	// CredentialPath is non-secret metadata. Credentials remain exclusively in
	// the shared auth directory, whose identity is validated before overlap.
	CredentialPath         string
	CredentialGeneration   uint64 `json:",omitempty"`
	Spent                  float64
	LastUsed               time.Time
	FirstAdmissionDeferred bool `json:",omitempty"`
	BreakerUntil           time.Time
	Fails, RetryCount      int
	RecoveryID             uint64
	Recovering             bool
	RecoveryOwner          string
}
type sharedRoute struct {
	Tenant, Prefix       string
	Active               int
	Success              bool
	LastSuccess, Expires time.Time
	Gap                  time.Duration
}
type sharedWaiter struct {
	ID, Owner string
	Route     RouteRequest
	Enqueued  time.Time
}
type sharedTurn struct {
	Tenant   string
	Sessions map[string]string
	HotBurst int
}
type sharedPolicy struct {
	MaxInFlight                         int
	Admission                           AdmissionConfig
	BreakerThreshold, RiskThreshold     int
	BreakerCooldown, BreakerCooldownMax time.Duration
	IdlePerHour, IdleMax                float64
}
type sharedState struct {
	Version      int
	Accounts     map[string]sharedAccount
	Leases       map[string]sharedLease
	Routes       map[string]map[string]sharedRoute
	ServiceTimes map[string]time.Duration
	LastPickAt   time.Time
	// Selection hints live with the lease. Older runtime writers can drop
	// them during overlap, in which case the next first admission resumes LRU.
	LastFirstAdmissionUID string `json:",omitempty"`
	NextFence             uint64
	Policy                sharedPolicy
	Waiters               map[string][]sharedWaiter
	Turns                 map[string]sharedTurn
}

func (p *Pool) SharedEnabled() bool { return p.shared.Load() != nil }
func (p *Pool) SharedError() error {
	if s := p.shared.Load(); s != nil {
		if f := s.fault.Load(); f != nil {
			return f.err
		}
	}
	return nil
}

// EnableShared must run before serving. Only the sole initial management owner
// may bootstrap; later releases must never import their stale local snapshots.
func (p *Pool) EnableShared(ctx context.Context, store *coordination.Store, owner string, alive func(string) (bool, error), bootstrap ...bool) error {
	if store == nil || owner == "" || alive == nil {
		return errors.New("shared pool requires an authority, owner and local owner guard")
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	p.mu.local.Lock()
	defer p.mu.local.Unlock()
	if p.SharedEnabled() {
		return errors.New("shared pool already enabled")
	}
	tx, err := store.Begin(ctx, "pool/runtime")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s := &sharedPool{store: store, owner: owner, alive: alive, firstAdmission: make(chan struct{}, 1)}
	raw := tx.Value()
	initializing := string(raw) == "null"
	if initializing {
		if len(bootstrap) == 0 || !bootstrap[0] {
			return errors.New("shared pool is not initialized by its management owner")
		}
		s.state = sharedState{Version: 1, Leases: map[string]sharedLease{}}
		s.state = s.capture(p)
	} else if err = json.Unmarshal(raw, &s.state); err != nil {
		return fmt.Errorf("decode shared pool: %w", err)
	}
	if (s.state.Version != 1 && s.state.Version != 2) || s.state.Accounts == nil || s.state.Leases == nil {
		return errors.New("incompatible shared pool state")
	}
	if initializing {
		encoded, encodeErr := json.Marshal(s.state)
		if encodeErr != nil {
			return encodeErr
		}
		err = commitRuntime(tx, s.state, encoded, nil)
	} else {
		if _, err = restoreObservations(tx, &s.state); err == nil {
			err = tx.CommitCurrent()
		}
	}
	if err != nil {
		return err
	}
	p.mu.pool = p
	p.persister = nil
	p.store = nil
	p.stateFp = ""
	p.dirty.Store(false)
	p.dirtySet = map[string]dirtyOp{}
	s.restore(p, s.state)
	p.shared.Store(s)
	return nil
}

// AttachSharedAuths binds credentials without adding/deleting shared accounts.
func (p *Pool) AttachSharedAuths(accounts []*auth.Auth) error {
	p.mu.Lock()
	for _, a := range accounts {
		if e := p.byUID[a.UID]; e != nil && e.credentialGeneration == 0 {
			// An explicit replacement may have committed after the startup file scan.
			// Never associate pre-scan credentials with a newer generation.
			e.a = a
		}
	}
	p.mu.Unlock()
	return p.SharedError()
}

func (s *sharedPool) fail(err error) {
	if err != nil {
		s.fault.CompareAndSwap(nil, &sharedFailure{fmt.Errorf("shared pool authority unavailable: %w", err)})
	}
}

// Keep production reads free of timers. These wrappers measure full runtime
// rows only, excluding observations, account restore and database encoding.
func (s *sharedPool) encodeState(state sharedState) ([]byte, error) {
	if s.observe == nil {
		return json.Marshal(state)
	}
	start := time.Now()
	raw, err := json.Marshal(state)
	s.observe("encode", time.Since(start), len(raw))
	return raw, err
}

func (s *sharedPool) decodeState(raw []byte, state *sharedState) error {
	if s.observe == nil {
		return json.Unmarshal(raw, state)
	}
	start := time.Now()
	err := json.Unmarshal(raw, state)
	s.observe("decode", time.Since(start), len(raw))
	return err
}

func (s *sharedPool) begin(p *Pool) {
	_ = s.beginContext(p, nil)
}

func (s *sharedPool) beginContext(p *Pool, admission context.Context) error {
	// An ambiguous commit is a permanent fence for this process. It must not
	// guess whether a state mutation succeeded and overwrite a newer revision.
	if s.fault.Load() != nil {
		s.hidden = p.byUID
		p.byUID = map[string]*entry{}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	// Cancel a blocked row acquisition, but detach before staging writes. A
	// caller abandoning the slot must never cancel a transaction at commit.
	var stop func() bool
	if admission != nil {
		stop = context.AfterFunc(admission, cancel)
	}
	var start time.Time
	if s.observe != nil {
		start = time.Now()
	}
	tx, err := s.store.Begin(ctx, "pool/runtime")
	if err == nil && s.observe != nil {
		s.observe("begin", time.Since(start), 0)
	}
	var raw json.RawMessage
	var state sharedState
	if err == nil {
		raw = tx.Value()
		if err = s.decodeState(raw, &state); err == nil && ((state.Version != 1 && state.Version != 2) || state.Accounts == nil || state.Leases == nil) {
			err = errors.New("incompatible shared pool state")
		}
	}
	var currentObservations observations
	if err == nil {
		currentObservations, err = restoreObservations(tx, &state)
	}
	var reaped bool
	if err == nil {
		reaped, err = s.reap(&state)
	}
	if stop != nil {
		stop()
		if requestErr := admission.Err(); requestErr != nil && (err == nil || errors.Is(ctx.Err(), context.Canceled)) {
			if tx != nil {
				_ = tx.Rollback()
			}
			cancel()
			return requestErr
		}
	}
	if err != nil {
		if tx != nil {
			_ = tx.Rollback()
		}
		cancel()
		s.fail(err)
		s.hidden = p.byUID
		p.byUID = map[string]*entry{}
		return nil
	}
	s.cancel = cancel
	s.observations = currentObservations
	s.tx = tx
	s.state = state
	// Only a failed transaction needs a rollback decode. Keep the original row
	// and companion observations, never a second mutable copy of the authority.
	s.original = raw
	s.reaped = reaped
	s.restore(p, state)
	// Compare the restored representation, not PostgreSQL's JSONB encoding or
	// a previous process-local snapshot. Reaping is tracked separately so its
	// changes still commit even when the caller only reads the pool.
	baseline := s.capture(p)
	for uid, account := range baseline.Accounts {
		// Restoring can expire model cooldowns or fill legacy credential paths.
		// These account changes must still be written back to the authority.
		account.State = state.Accounts[uid].State
		account.CredentialPath = state.Accounts[uid].CredentialPath
		baseline.Accounts[uid] = canonicalSharedAccount(account)
	}
	s.baseline = cloneSharedBaseline(baseline)
	return nil
}

func (s *sharedPool) finish(p *Pool) {
	if s.hidden != nil {
		p.byUID = s.hidden
		s.hidden = nil
		return
	}
	if s.tx == nil {
		return
	}
	tx := s.tx
	s.tx = nil
	// Reclaim idle expired routes during ordinary transactions, rather than
	// retaining them until MaxSessions is reached. Running streams keep theirs.
	p.pruneLeasesLocked(time.Now())
	next := s.capture(p)
	var err error
	if !s.reaped && reflect.DeepEqual(next, s.baseline) {
		err = tx.CommitCurrent()
	} else {
		var raw []byte
		if raw, err = s.encodeState(next); err == nil {
			// No listeners need a wakeup when the queue is empty. Registering
			// a ticket cannot free capacity and must not wake its own waiter.
			if len(next.Waiters) > 0 && (s.reaped || !addedWaiter(s.baseline.Waiters, next.Waiters)) {
				tx.NotifyOnCommit()
			}
			err = commitRuntime(tx, next, raw, s.observations)
		} else {
			tx.Rollback()
		}
	}
	s.baseline = sharedState{}
	s.reaped = false
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if err != nil {
		s.fail(err)
		var before sharedState
		if decodeErr := s.decodeState(s.original, &before); decodeErr == nil {
			applyObservations(&before, s.observations)
			s.restore(p, before)
		}
		s.original = nil
		s.observations = nil
		return
	}
	s.original = nil
	s.observations = nil
	s.state = next
	p.dirty.Store(false)
	p.dirtySet = map[string]dirtyOp{}
}

func (s *sharedPool) capture(p *Pool) sharedState {
	r := s.state
	r.Version = 1
	r.Accounts = make(map[string]sharedAccount, len(p.byUID))
	r.Routes = map[string]map[string]sharedRoute{}
	if r.Leases == nil {
		r.Leases = map[string]sharedLease{}
	}
	for uid, e := range p.byUID {
		owner := ""
		if e.authRecovering {
			owner = s.state.Accounts[uid].RecoveryOwner
			if owner == "" {
				owner = s.owner
			}
		}
		path := e.a.Snapshot().FilePath
		// A candidate that cannot yet read a newly enrolled file must not erase
		// the owner's metadata. AttachSharedAuths can fill legacy empty paths.
		if path == "" {
			path = s.state.Accounts[uid].CredentialPath
		}
		// Legacy writers cannot enforce a custom policy or a pending operation.
		if e.credentialGeneration > 0 || e.policy.Custom() || e.label != "" || e.deleting || len(e.pendingGroups) > 0 {
			r.Version = 2
		}
		r.Accounts[uid] = canonicalSharedAccount(sharedAccount{State: p.stateAccountOfLocked(e), CredentialPath: path, CredentialGeneration: e.credentialGeneration, Spent: e.spent, LastUsed: e.lastUsed, FirstAdmissionDeferred: e.firstAdmissionDeferred, BreakerUntil: e.breakerUntil, Fails: e.fails, RetryCount: e.retryCount, RecoveryID: e.authRecoveryID, Recovering: e.authRecovering, RecoveryOwner: owner})
	}
	for uid, routes := range p.routeLeases {
		r.Routes[uid] = map[string]sharedRoute{}
		for key, l := range routes {
			r.Routes[uid][key] = sharedRoute{l.tenant, l.prefix, l.active, l.success, l.lastSuccess, l.expires, l.gap}
		}
	}
	r.ServiceTimes = p.serviceTimes
	r.LastPickAt = p.lastPickAt
	r.LastFirstAdmissionUID = p.lastFirstAdmissionUID
	r.Waiters = map[string][]sharedWaiter{}
	r.Turns = map[string]sharedTurn{}
	for uid, q := range p.waiters {
		for _, w := range q {
			r.Waiters[uid] = append(r.Waiters[uid], sharedWaiter{w.id, w.owner, w.route, w.enqueued})
		}
	}
	for uid, t := range p.queueTurns {
		r.Turns[uid] = sharedTurn{t.tenant, t.sessions, t.hotBurst}
	}
	r.Policy = sharedPolicy{p.maxInFlight, p.admission, p.breakerThreshold, p.riskDisableThreshold, p.breakerCooldown, p.breakerCooldownMax, p.idleWeightPerHour, p.idleWeightMax}
	return r
}

func (s *sharedPool) restore(p *Pool, r sharedState) {
	s.restoreAt(p, r, time.Now())
}

func (s *sharedPool) restoreAt(p *Pool, r sharedState, sampledAt time.Time) {
	next := map[string]*entry{}
	for uid, account := range r.Accounts {
		a := &auth.Auth{UID: uid}
		if old := p.byUID[uid]; old != nil && old.credentialGeneration == account.CredentialGeneration {
			a = old.a
		}
		path := a.Snapshot().FilePath
		if account.CredentialPath != "" && (path == "" || path != account.CredentialPath) {
			// This is a read-only snapshot, never a refresh/save under the pool
			// authority lock. A missing, malformed, or mismatched file disables
			// only this local account until a subsequent restore can load it.
			a = &auth.Auth{UID: uid}
			if raw, err := os.ReadFile(account.CredentialPath); err == nil {
				if loaded, err := auth.Parse(raw); err == nil && loaded.UID == uid {
					loaded.FilePath = account.CredentialPath
					a = loaded
				}
			}
		}
		v := account.State
		e := &entry{a: a, credentialGeneration: account.CredentialGeneration, disableCause: v.DisableCause, policy: loadPolicy(v.Scheduling), label: v.Label, unknownCharges: v.UnknownCharges, chargeRevision: v.ChargeRevision, pendingGroups: v.PendingGroups, deleting: v.Deleting, credits: v.Credits, capacitySize: v.CapacitySize, capacityRemain: v.CapacityRemain, capacityUsed: v.CapacityUsed, cycleCapacitySize: v.CycleCapacitySize, cycleCapacityRemain: v.CycleCapacityRemain, cycleCapacityUsed: v.CycleCapacityUsed, creditUpdatedAt: v.CreditUpdatedAt, disabled: v.Disabled, reason: v.Reason, until: v.Until, coolKind: v.CoolKind, confirmedExhaustion: v.ConfirmedExhaustion, modelCooldowns: loadModelCooldownsAt(v.ModelCooldowns, sampledAt), successCount: v.SuccessCount, errTotal: v.ErrTotal, lastErr: v.LastErr, lastSuccess: v.LastSuccess, riskStrikes: v.RiskStrikes, authUntil: v.AuthUntil, spent: account.Spent, lastUsed: account.LastUsed, breakerUntil: account.BreakerUntil, fails: account.Fails, retryCount: account.RetryCount, authRecoveryID: account.RecoveryID, authRecovering: account.Recovering}
		// During overlap an older member can omit the new field while
		// releasing an unrelated lease. Retain evidence this member already
		// saw only for the same credential, charge revision and live window.
		// A legacy row alone never establishes credit exhaustion.
		if old := p.byUID[uid]; !e.confirmedExhaustion && old != nil && old.confirmedExhaustion &&
			old.a == a && old.chargeRevision == e.chargeRevision && old.coolKind == CoolHard &&
			e.coolKind == CoolHard && old.until.Equal(e.until) && sampledAt.Before(e.until) {
			e.confirmedExhaustion = true
		}
		e.firstAdmissionDeferred = account.FirstAdmissionDeferred
		next[uid] = e
	}
	for _, lease := range r.Leases {
		if e := next[lease.UID]; e != nil {
			e.inFlight.Add(1)
		}
	}
	p.byUID = next
	p.routeLeases = map[string]map[string]*routeLease{}
	p.leaseCount = 0
	for uid, routes := range r.Routes {
		p.routeLeases[uid] = map[string]*routeLease{}
		for key, l := range routes {
			p.routeLeases[uid][key] = &routeLease{l.Tenant, l.Prefix, l.Active, l.Success, l.LastSuccess, l.Expires, l.Gap}
			p.leaseCount++
		}
	}
	p.serviceTimes = r.ServiceTimes
	if p.serviceTimes == nil {
		p.serviceTimes = map[string]time.Duration{}
	}
	p.lastPickAt = r.LastPickAt
	p.lastFirstAdmissionUID = r.LastFirstAdmissionUID
	p.waiters = map[string][]*slotWaiter{}
	p.queueTurns = map[string]*queueTurn{}
	p.totalWaiters = 0
	for uid, q := range r.Waiters {
		for _, w := range q {
			p.waiters[uid] = append(p.waiters[uid], &slotWaiter{id: w.ID, owner: w.Owner, route: w.Route, enqueued: w.Enqueued})
			p.totalWaiters++
		}
	}
	for uid, t := range r.Turns {
		p.queueTurns[uid] = &queueTurn{t.Tenant, t.Sessions, t.HotBurst}
	}
	p.maxInFlight = r.Policy.MaxInFlight
	p.admission = r.Policy.Admission
	p.breakerThreshold = r.Policy.BreakerThreshold
	p.riskDisableThreshold = r.Policy.RiskThreshold
	p.breakerCooldown = r.Policy.BreakerCooldown
	p.breakerCooldownMax = r.Policy.BreakerCooldownMax
	p.idleWeightPerHour = r.Policy.IdlePerHour
	p.idleWeightMax = r.Policy.IdleMax
}

func (s *sharedPool) reap(r *sharedState) (bool, error) {
	changed := false
	owners := map[string]bool{}
	for _, lease := range r.Leases {
		owners[lease.Owner] = false
	}
	for _, a := range r.Accounts {
		if a.Recovering {
			owners[a.RecoveryOwner] = false
		}
	}
	for _, q := range r.Waiters {
		for _, w := range q {
			owners[w.Owner] = false
		}
	}
	for owner := range owners {
		alive, err := s.alive(owner)
		if err != nil {
			return false, err
		}
		owners[owner] = alive
	}
	for id, l := range r.Leases {
		if !owners[l.Owner] {
			delete(r.Leases, id)
			changed = true
			if l.Routed {
				if route, ok := r.Routes[l.UID][routeLeaseKey(l.Route)]; ok && route.Active > 0 {
					route.Active--
					r.Routes[l.UID][routeLeaseKey(l.Route)] = route
				}
			}
		}
	}
	for uid, a := range r.Accounts {
		if a.Recovering && !owners[a.RecoveryOwner] {
			a.Recovering = false
			a.RecoveryID++
			a.RecoveryOwner = ""
			r.Accounts[uid] = a
			changed = true
		}
	}
	for uid, q := range r.Waiters {
		keep := q[:0]
		for _, w := range q {
			if owners[w.Owner] {
				keep = append(keep, w)
			}
		}
		if len(keep) != len(q) {
			changed = true
		}
		if len(keep) == 0 {
			delete(r.Waiters, uid)
			delete(r.Turns, uid)
			changed = true
		} else {
			r.Waiters[uid] = keep
		}
	}
	return changed, nil
}

// AcquireShared selects and reserves with one authority transaction. It never
// waits for a release-wide drain and never returns an uncommitted reservation.
func (p *Pool) AcquireShared(model string, r RouteRequest, tried, allow map[string]bool, preferredUID string, useRoute bool) (*auth.Auth, Lease, error) {
	return p.acquireShared(nil, model, r, tried, allow, preferredUID, useRoute)
}

// AcquireSharedContext also bounds lock acquisition by ctx. Once a lease is
// staged, commit is owned by the pool. Cancellation after commit releases it.
func (p *Pool) AcquireSharedContext(ctx context.Context, model string, r RouteRequest, tried, allow map[string]bool, preferredUID string, useRoute bool) (*auth.Auth, Lease, error) {
	return p.acquireShared(ctx, model, r, tried, allow, preferredUID, useRoute)
}

func (p *Pool) acquireShared(ctx context.Context, model string, r RouteRequest, tried, allow map[string]bool, preferredUID string, useRoute bool) (*auth.Auth, Lease, error) {
	if !p.SharedEnabled() {
		return nil, Lease{}, errors.New("shared pool is not enabled")
	}
	if ctx == nil {
		p.mu.Lock()
	} else if err := p.mu.lockContext(ctx); err != nil {
		return nil, Lease{}, err
	}
	s := p.shared.Load()
	if err := p.SharedError(); err != nil {
		p.mu.Unlock()
		return nil, Lease{}, err
	}
	if ctx != nil && ctx.Err() != nil {
		p.mu.Unlock()
		return p.finishSharedAcquire(ctx, nil, Lease{})
	}
	model = normalizeModel(model)
	// A candidate may not yet have observed an account added by the owner.
	excluded := tried
	if preferredUID != "" && useRoute && r.NoAlternatives {
		// This request cannot use a different account, including for soft
		// reservations. Check the local attachment of the target alone.
		if e := p.byUID[preferredUID]; e == nil || e.a.Snapshot().FilePath == "" {
			p.mu.Unlock()
			return p.finishSharedAcquire(ctx, nil, Lease{})
		}
	} else {
		excluded = make(map[string]bool, len(tried))
		for k, v := range tried {
			excluded[k] = v
		}
		now := time.Now()
		for uid, e := range p.byUID {
			if e.a.Snapshot().FilePath == "" || r.CreditReplacement && !e.healthyForModel(model, now) {
				excluded[uid] = true
			}
		}
	}
	var a *auth.Auth
	if preferredUID != "" {
		if useRoute {
			now := time.Now()
			if p.readyRouteLocked(preferredUID, model, excluded, allow, now) && !(p.reservedLocked(preferredUID, r, now) && p.alternativeLocked(preferredUID, model, r, excluded, allow, now)) {
				a = p.byUID[preferredUID].a
				p.markUsedLocked(p.byUID[preferredUID])
			}
		} else if !excluded[preferredUID] && (allow == nil || allow[preferredUID]) {
			a = p.pickByUIDForModelLocked(preferredUID, model)
		}
	} else if useRoute {
		uid := p.recommendRouteLocked(model, r, excluded, allow, time.Now())
		if uid != "" {
			a = p.byUID[uid].a
			p.markUsedLocked(p.byUID[uid])
		} else if allow == nil {
			a = p.pickForModelLocked(model, excluded)
		} else {
			a = p.pickForModelAllowLocked(model, excluded, allow)
		}
	} else if allow == nil {
		a = p.pickForModelLocked(model, excluded)
	} else {
		a = p.pickForModelAllowLocked(model, excluded, allow)
	}
	var lease Lease
	if a != nil {
		var nonce [24]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			p.mu.Unlock()
			return nil, Lease{}, err
		}
		lease = p.reserveSharedLocked(s, a.UID, r, useRoute, nonce)
	}
	p.mu.Unlock()
	return p.finishSharedAcquire(ctx, a, lease)
}

func (p *Pool) finishSharedAcquire(ctx context.Context, a *auth.Auth, lease Lease) (*auth.Auth, Lease, error) {
	if err := p.SharedError(); err != nil {
		if lease.ID != "" {
			return nil, Lease{}, &accountpolicy.LeaseAdmissionError{Cause: err}
		}
		return nil, Lease{}, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if lease.ID != "" {
				releaseErr := p.ReleaseLease(lease)
				return nil, Lease{}, &accountpolicy.LeaseAdmissionError{Cause: err, ReleaseConfirmed: releaseErr == nil}
			}
			return nil, Lease{}, err
		}
	}
	return a, lease, nil
}

func (p *Pool) reserveSharedLocked(s *sharedPool, uid string, r RouteRequest, useRoute bool, nonce [24]byte) Lease {
	s.state.NextFence++
	lease := Lease{hex.EncodeToString(nonce[:]), uid, s.owner, s.state.NextFence}
	s.state.Leases[lease.ID] = sharedLease{Lease: lease, Route: r, Routed: useRoute}
	p.byUID[uid].inFlight.Add(1)
	if useRoute {
		p.startRouteLocked(uid, r, time.Now())
	}
	return lease
}

func (p *Pool) ReleaseLease(lease Lease) error {
	if !p.SharedEnabled() {
		return errors.New("shared pool is not enabled")
	}
	p.mu.Lock()
	s := p.shared.Load()
	if err := p.SharedError(); err != nil {
		p.mu.Unlock()
		return err
	}
	l, exists := s.state.Leases[lease.ID]
	if exists {
		if l.Lease != lease || lease.Owner != s.owner {
			p.mu.Unlock()
			return errors.New("lease ownership mismatch")
		}
		delete(s.state.Leases, lease.ID)
		if l.Routed {
			if route := p.routeLeases[l.UID][routeLeaseKey(l.Route)]; route != nil && route.active > 0 {
				route.active--
			}
		}
		if e := p.byUID[l.UID]; e != nil && e.inFlight.Load() > 0 {
			e.inFlight.Add(-1)
			p.notifyWaiterLocked(l.UID)
		}
	}
	p.mu.Unlock()
	return p.SharedError()
}

// WaitAcquireShared retains the normal bounded, fair account queue across
// overlapping processes. It is unrelated to release draining; ready accounts
// continue accepting work throughout a deployment.
func (p *Pool) WaitAcquireShared(ctx context.Context, uid, model string, maxPending, maxTotal int, route RouteRequest, tried, allow map[string]bool, recheck ...func() (map[string]bool, error)) (*auth.Auth, Lease, error) {
	return p.waitAcquireShared(ctx, uid, model, maxPending, maxTotal, route, tried, allow, sharedWaitStrategy{notices: true, fallback: time.Second}, recheck...)
}

func addedWaiter(before, after map[string][]sharedWaiter) bool {
	for uid, q := range after {
		if len(q) > len(before[uid]) {
			return true
		}
	}
	return false
}

type sharedWaitStrategy struct {
	directIfReady bool
	alternatives  QueueAlternatives
	notices       bool
	fallback      time.Duration
	// Isolated tests can fail or drop hints without failing the authority.
	changes func(context.Context) (<-chan struct{}, error)
}

// Keeping the strategy explicit lets the isolated benchmark replay the exact
// same queued work with the previous 100ms polling policy.
func (p *Pool) waitAcquireShared(ctx context.Context, uid, model string, maxPending, maxTotal int, route RouteRequest, tried, allow map[string]bool, strategy sharedWaitStrategy, recheck ...func() (map[string]bool, error)) (*auth.Auth, Lease, error) {
	if !p.SharedEnabled() {
		return nil, Lease{}, errors.New("shared pool is not enabled")
	}
	if maxPending <= 0 || maxTotal <= 0 {
		return nil, Lease{}, ErrWaitQueueFull
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, Lease{}, err
	}
	id := hex.EncodeToString(nonce[:])
	model = normalizeModel(model)
	registered := false
	defer func() {
		if registered {
			p.mu.Lock()
			for _, w := range p.waiters[uid] {
				if w.id == id {
					p.removeWaiterLocked(uid, w)
					break
				}
			}
			p.mu.Unlock()
		}
	}()
	ticker := time.NewTicker(strategy.fallback)
	defer ticker.Stop()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		var changed <-chan struct{}
		if strategy.notices {
			// Subscribe BEFORE the authority recheck. A commit in the read/wait
			// gap closes this generation; a disconnect also wakes it. Notification
			// failure falls back to polling and cannot bypass the authority fence.
			subscribe := strategy.changes
			if subscribe == nil {
				subscribe = p.shared.Load().store.Changes
			}
			var notificationErr error
			changed, notificationErr = subscribe(ctx)
			if notificationErr != nil {
				changed = nil
			}
		}
		if route.NoAlternatives && ctx.Err() != nil {
			return nil, Lease{}, ctx.Err()
		}
		if err := recheckRouteScope(allow, recheck); err != nil {
			return nil, Lease{}, err
		}
		if err := ctx.Err(); err != nil {
			return nil, Lease{}, err
		}
		if err := p.mu.lockForRoute(ctx, route); err != nil {
			return nil, Lease{}, err
		}
		s := p.shared.Load()
		if err := p.SharedError(); err != nil {
			p.mu.Unlock()
			return nil, Lease{}, err
		}
		e := p.byUID[uid]
		now := time.Now()
		if e == nil || e.a.Snapshot().FilePath == "" || !e.healthyForModel(model, now) || tried[uid] || (allow != nil && !allow[uid]) {
			p.mu.Unlock()
			return nil, Lease{}, ErrAccountUnavailable
		}
		if p.reservedLocked(uid, route, now) && p.alternativeLocked(uid, model, route, tried, allow, now) {
			p.mu.Unlock()
			return nil, Lease{}, ErrRouteReserved
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, Lease{}, err
		}
		var waiter *slotWaiter
		if !registered {
			strategy.alternatives.Sample.record(ctx, uid, len(p.waiters[uid]), e)
			// A busy plan may have cleared between observation and registration.
			// In that case we consume no queue capacity, even if unrelated queues
			// have filled the global budget. Existing waiters always take priority.
			direct := strategy.directIfReady && !p.inFlightFull(e)
			if !direct && (len(p.waiters[uid]) >= maxPending || p.totalWaiters >= maxTotal) {
				p.mu.Unlock()
				return nil, Lease{}, ErrWaitQueueFull
			}
			if !direct && p.admission.FairQueue && route.Session != "" {
				pending := 0
				for _, w := range p.waiters[uid] {
					if w.route.Tenant == route.Tenant && w.route.Session == route.Session {
						pending++
					}
				}
				if pending >= min(maxPending, p.admission.MaxPendingPerSession) {
					p.mu.Unlock()
					return nil, Lease{}, ErrSessionQueueFull
				}
			}
			waiter = &slotWaiter{id: id, owner: s.owner, route: route, enqueued: now}
			p.waiters[uid] = append(p.waiters[uid], waiter)
			p.totalWaiters++
			registered = true
		} else {
			for _, w := range p.waiters[uid] {
				if w.id == id {
					waiter = w
					break
				}
			}
			if waiter == nil {
				p.mu.Unlock()
				return nil, Lease{}, errors.New("shared queue reservation disappeared")
			}
		}
		selected, actual := p.queuedRouteLocked(uid, model, waiter, tried, allow, strategy.alternatives, now)
		if selected != "" {
			e = p.byUID[selected]
			p.markUsedLocked(e)
			e.inFlight.Add(1)
			p.startRouteLocked(selected, actual, now)
			p.removeWaiterLocked(uid, waiter)
			registered = false
			s.state.NextFence++
			lease := Lease{id, selected, s.owner, s.state.NextFence}
			s.state.Leases[id] = sharedLease{lease, actual, true}
			a := e.a
			p.mu.Unlock()
			return p.finishSharedAcquire(ctx, a, lease)
		}
		// In a saturated pool there is no reason to wake every waiter at the
		// grace boundary. A later release wakes this generation via Changes.
		// Only arm a timer for an alternative with capacity right now.
		var wake <-chan time.Time
		if strategy.alternatives.hasPendingSlot(p, model, tried, allow, now) {
			wake = strategy.alternatives.wake(now, &timer)
		}
		p.mu.Unlock()
		if err := p.SharedError(); err != nil {
			return nil, Lease{}, err
		}
		select {
		case <-ctx.Done():
			return nil, Lease{}, ctx.Err()
		case <-wake:
		case <-changed:
		case <-ticker.C:
		}
	}
}

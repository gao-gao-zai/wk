package pool

import (
	"context"
	"errors"
	"maps"
	"sort"
	"time"

	"workbuddy2api/internal/auth"
)

var ErrAccountUnavailable = errors.New("account unavailable for model")
var ErrWaitQueueFull = errors.New("account wait queue full")
var ErrRouteReserved = errors.New("account reserved for active sessions")
var ErrSessionQueueFull = errors.New("session wait queue full")
var ErrRouteScopeChanged = errors.New("route account scope changed")
var ErrRouteScopeRevoked = errors.New("route account scope revoked")

// Recheck outside the pool lock: resolving a principal may read shared groups.
// A changed set returns to the caller to select again within its original budget.
func recheckRouteScope(allow map[string]bool, recheck []func() (map[string]bool, error)) error {
	if len(recheck) == 0 || recheck[0] == nil {
		return nil
	}
	latest, err := recheck[0]()
	if err != nil {
		return err
	}
	if (latest == nil) != (allow == nil) || !maps.Equal(latest, allow) {
		return ErrRouteScopeChanged
	}
	return nil
}

type slotWaiter struct {
	id, owner string // populated only for cross-process overlap queues
	notify    chan struct{}
	route     RouteRequest
	enqueued  time.Time
}

type queueTurn struct {
	tenant   string
	sessions map[string]string
	hotBurst int
}

// RoutingState separates health from instantaneous capacity. Observations are
// advisory; reservation must still happen under the pool lock.
type RoutingState struct {
	UID            string
	Healthy        bool
	Unattached     bool // shared credential is not available to this member
	Weight         float64
	InFlight       int
	Limit          int
	Waiting        int
	ActiveSessions int
	HotSessions    int
}

// RoutingAccount is the minimum information needed to intersect a caller's
// selection with attached accounts and enforce region-wide holds.
type RoutingAccount struct {
	UID, Region       string
	Disabled, Cooling bool
}

func (p *Pool) RoutingAccounts(ctx context.Context, allow map[string]bool) ([]RoutingAccount, error) {
	scope := maps.Clone(allow)
	var out []RoutingAccount
	if err := p.readCurrentContext(ctx, func() {
		now := time.Now()
		for uid, e := range p.byUID {
			if e.a == nil || scope != nil && !scope[uid] {
				continue
			}
			out = append(out, RoutingAccount{UID: uid, Region: e.a.Region(), Disabled: e.disabled,
				Cooling: now.Before(e.until) || now.Before(e.breakerUntil) || now.Before(e.authUntil) || e.authRecovering})
		}
	}); err != nil {
		return nil, err
	}
	if err := p.SharedError(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *Pool) HealthyUIDs() []string { return p.HealthyUIDsForModel("") }
func (p *Pool) HealthyForModel(uid, model string) bool {
	var healthy bool
	p.readCurrent(func() {
		e := p.byUID[uid]
		healthy = e != nil && e.healthyForModel(normalizeModel(model), time.Now())
	})
	return healthy && p.SharedError() == nil
}
func (p *Pool) HealthyUIDsForModel(model string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	var out []string
	for uid, e := range p.byUID {
		if e.healthyForModel(normalizeModel(model), now) {
			out = append(out, uid)
		}
	}
	sort.Strings(out)
	return out
}

func (p *Pool) RoutingStates(model string, allow map[string]bool) []RoutingState {
	var out []RoutingState
	p.readCurrent(func() { out = p.routingStatesLocked(model, allow) })
	return out
}

// RoutingStatesContext retains shared read coalescing. An expired reader does
// not keep the batch alive or receive its result after the deadline.
func (p *Pool) RoutingStatesContext(ctx context.Context, model string, allow map[string]bool) ([]RoutingState, error) {
	scope := maps.Clone(allow)
	var out []RoutingState
	if err := p.readCurrentContext(ctx, func() { out = p.routingStatesLocked(model, scope) }); err != nil {
		return nil, err
	}
	if err := p.SharedError(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *Pool) routingStatesLocked(model string, allow map[string]bool) []RoutingState {
	now := time.Now()
	out := make([]RoutingState, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if allow != nil && !allow[uid] {
			continue
		}
		active, hot := p.routePressureLocked(uid, now)
		out = append(out, RoutingState{
			UID: uid, Healthy: e.healthyForModel(normalizeModel(model), now),
			Unattached: p.SharedEnabled() && e.a.Snapshot().FilePath == "", Weight: e.policy.WeightFactor(),
			InFlight: int(e.inFlight.Load()), Limit: p.maxInFlight, Waiting: len(p.waiters[uid]), ActiveSessions: active, HotSessions: hot,
		})
	}
	return out
}

// ConfirmedExhaustionContext is only needed after a failed reservation or
// dispatch check. Check the current cooldown, not a routing hint or balance.
func (p *Pool) ConfirmedExhaustionContext(ctx context.Context, uid, model string, held *auth.Auth) (bool, error) {
	var confirmed bool
	if err := p.readCurrentContext(ctx, func() {
		e := p.byUID[uid]
		now := time.Now()
		confirmed = e != nil && (held == nil || held == e.a) && !e.disabled && !e.deleting &&
			!e.authRecovering && !now.Before(e.authUntil) && e.policyBlock(model) == "" &&
			e.confirmedExhaustion && e.coolKind == CoolHard && now.Before(e.until)
	}); err != nil {
		return false, err
	}
	return confirmed, p.SharedError()
}

// Tenant rotation prevents multiple session IDs from buying more queue turns.
// Within each tenant, sessions rotate. Aging overrides cache priority and
// rotation so cold/older requests cannot be indefinitely overtaken.
func (p *Pool) nextWaiterLocked(uid string, now time.Time) *slotWaiter {
	q := p.waiters[uid]
	if len(q) == 0 {
		return nil
	}
	turn := p.queueTurns[uid]
	if turn == nil && p.admission.FairQueue && q[0].route.Tenant != "" {
		turn = &queueTurn{sessions: map[string]string{}}
		p.queueTurns[uid] = turn
	}
	t := QueueTurn{}
	if turn != nil {
		t = QueueTurn{turn.tenant, turn.sessions, turn.hotBurst}
	}
	index := NextQueueIndex(len(q), p.admission.FairQueue, p.admission.QueueAging, t, now, func(i int) (RouteRequest, time.Time) { return q[i].route, q[i].enqueued }, func(r RouteRequest) bool { return p.hotRouteLocked(uid, r, now) })
	return q[index]
}

func (p *Pool) notifyWaiterLocked(uid string) {
	if w := p.nextWaiterLocked(uid, time.Now()); w != nil {
		select {
		case w.notify <- struct{}{}:
		default:
		}
	}
}

func (p *Pool) removeWaiterLocked(uid string, w *slotWaiter) {
	q := p.waiters[uid]
	found := false
	for i, v := range q {
		if v == w {
			q = append(q[:i], q[i+1:]...)
			found = true
			break
		}
	}
	if !found {
		return
	}
	p.totalWaiters--
	if len(q) == 0 {
		delete(p.waiters, uid)
		delete(p.queueTurns, uid)
	} else {
		p.waiters[uid] = q
		if turn := p.queueTurns[uid]; turn != nil {
			present := map[string]bool{}
			for _, pending := range q {
				present[pending.route.Tenant] = true
			}
			for tenant := range turn.sessions {
				if !present[tenant] {
					delete(turn.sessions, tenant)
				}
			}
		}
		p.notifyWaiterLocked(uid)
	}
}

// WaitAndAcquireByUIDForModel is the identity-free FIFO compatibility path.
// Route-aware callers use tenant/session rotation and aging when configured.
// Ordinary selectors cannot jump either queue; cancellation removes waiters.
func (p *Pool) WaitAndAcquireByUIDForModel(ctx context.Context, uid, model string, maxPending, maxTotal int) (*auth.Auth, error) {
	return p.WaitAndAcquireByUIDForRoute(ctx, uid, model, maxPending, maxTotal, RouteRequest{}, nil, nil)
}

func (p *Pool) WaitAndAcquireByUIDForRoute(ctx context.Context, uid, model string, maxPending, maxTotal int, route RouteRequest, tried, allow map[string]bool, recheck ...func() (map[string]bool, error)) (*auth.Auth, error) {
	return p.waitLocalRoute(ctx, uid, model, maxPending, maxTotal, route, tried, allow, QueueAlternatives{}, recheck...)
}

func (p *Pool) waitLocalRoute(ctx context.Context, uid, model string, maxPending, maxTotal int, route RouteRequest, tried, allow map[string]bool, alternatives QueueAlternatives, recheck ...func() (map[string]bool, error)) (*auth.Auth, error) {
	if p.SharedEnabled() {
		return nil, errors.New("shared admission requires an explicit request lease")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxPending <= 0 || maxTotal <= 0 {
		return nil, ErrWaitQueueFull
	}
	model = normalizeModel(model)
	w := &slotWaiter{notify: make(chan struct{}, 1), route: route, enqueued: time.Now()}
	if err := p.mu.lockForRoute(ctx, route); err != nil {
		return nil, err
	}
	if route.NoAlternatives && ctx.Err() != nil {
		p.mu.Unlock()
		return nil, ctx.Err()
	}
	e := p.byUID[uid]
	if e == nil || !e.healthyForModel(model, time.Now()) {
		p.mu.Unlock()
		return nil, ErrAccountUnavailable
	}
	if (allow != nil && !allow[uid]) || tried[uid] {
		p.mu.Unlock()
		return nil, ErrAccountUnavailable
	}
	if p.reservedLocked(uid, route, time.Now()) && p.alternativeLocked(uid, model, route, tried, allow, time.Now()) {
		p.mu.Unlock()
		return nil, ErrRouteReserved
	}
	alternatives.Sample.record(ctx, uid, len(p.waiters[uid]), e)
	if len(p.waiters[uid]) >= maxPending || p.totalWaiters >= maxTotal {
		p.mu.Unlock()
		return nil, ErrWaitQueueFull
	}
	if p.admission.FairQueue && route.Session != "" {
		pending := 0
		for _, other := range p.waiters[uid] {
			if other.route.Tenant == route.Tenant && other.route.Session == route.Session {
				pending++
			}
		}
		if pending >= min(maxPending, p.admission.MaxPendingPerSession) {
			p.mu.Unlock()
			return nil, ErrSessionQueueFull
		}
	}
	if p.waiters == nil {
		p.waiters = map[string][]*slotWaiter{}
	}
	p.waiters[uid] = append(p.waiters[uid], w)
	p.totalWaiters++
	p.mu.Unlock()
	// Health/config changes need not signal capacity; periodic recheck covers
	// those transitions without a permanent worker goroutine per account.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	registered := true
	defer func() {
		if registered {
			p.mu.Lock()
			p.removeWaiterLocked(uid, w)
			p.mu.Unlock()
		}
	}()
	for {
		if route.NoAlternatives && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := recheckRouteScope(allow, recheck); err != nil {
			return nil, err
		}
		if err := p.mu.lockForRoute(ctx, route); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		e = p.byUID[uid]
		if e == nil || !e.healthyForModel(model, time.Now()) {
			p.mu.Unlock()
			return nil, ErrAccountUnavailable
		}
		if p.reservedLocked(uid, route, time.Now()) && p.alternativeLocked(uid, model, route, tried, allow, time.Now()) {
			p.mu.Unlock()
			return nil, ErrRouteReserved
		}
		now := time.Now()
		selected, actual := p.queuedRouteLocked(uid, model, w, tried, allow, alternatives, now)
		if selected != "" {
			e = p.byUID[selected]
			p.markUsedLocked(e)
			e.inFlight.Add(1)
			p.startRouteLocked(selected, actual, now)
			a := e.a
			p.removeWaiterLocked(uid, w)
			registered = false
			if route.NoAlternatives && ctx.Err() != nil {
				_ = p.releaseRouteLocked(selected, actual)
				p.mu.Unlock()
				return nil, ctx.Err()
			}
			p.mu.Unlock()
			return a, nil
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-alternatives.wake(now, &timer):
		case <-w.notify:
		case <-ticker.C:
		}
	}
}

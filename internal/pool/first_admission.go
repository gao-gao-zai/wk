package pool

import (
	"context"
	"crypto/rand"
	"time"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/session"
)

// Equal-weight first placements spread across idle accounts before filling
// another slot. Do not change the ranking of warm routes or borrowed slots.
func (p *Pool) firstRouteLocked(model string, r RouteRequest, allow map[string]bool, now time.Time) string {
	var best, reserved string
	var weight float64
	shared := p.SharedEnabled()
	excluded := make(map[string]bool)
	less := func(uid, other string) bool {
		if other == "" {
			return true
		}
		a, b := p.byUID[uid], p.byUID[other]
		if x, y := a.inFlight.Load(), b.inFlight.Load(); x != y {
			return x < y
		}
		if !a.lastUsed.Equal(b.lastUsed) {
			return a.lastUsed.Before(b.lastUsed)
		}
		return uid < other
	}
	mixed := false
	for uid, e := range p.byUID {
		if shared && e.a.Snapshot().FilePath == "" {
			excluded[uid] = true
			continue
		}
		if !p.readyRouteLocked(uid, model, nil, allow, now) {
			continue
		}
		w := e.policy.WeightFactor()
		if weight != 0 && weight != w {
			mixed = true
		}
		weight = w
		if p.reservedLocked(uid, r, now) {
			if less(uid, reserved) {
				reserved = uid
			}
		} else if less(uid, best) {
			best = uid
		}
	}
	if mixed {
		return p.recommendRouteLocked(model, r, excluded, allow, now)
	}
	if best == "" {
		return reserved
	}
	return best
}

// AcquireNewRoute never queues. A nil account without an error means a
// binding or prefix appeared, or no slot was eligible. Re-plan normally.
func (p *Pool) AcquireNewRoute(ctx context.Context, model string, r RouteRequest, allow map[string]bool, router *session.Router, legacy string, hasPrefix func([]RoutingState) bool) (*auth.Auth, Lease, session.Lease, error) {
	s := p.shared.Load()
	var nonce [24]byte
	if s != nil {
		// Keep a burst of new writers out of the release/waiter lock queue.
		select {
		case s.firstAdmission <- struct{}{}:
			defer func() { <-s.firstAdmission }()
		case <-ctx.Done():
			return nil, Lease{}, session.Lease{}, ctx.Err()
		}
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, Lease{}, session.Lease{}, err
		}
	}
	model = normalizeModel(model)
	p.mu.Lock()
	a, l, binding, err := p.acquireNewLocked(ctx, s, nonce, model, r, allow, router, legacy, hasPrefix)
	p.mu.Unlock()
	if failure := p.SharedError(); failure != nil {
		if l.ID != "" {
			return nil, Lease{}, session.Lease{}, &accountpolicy.LeaseAdmissionError{Cause: failure}
		}
		return nil, Lease{}, session.Lease{}, failure
	}
	return a, l, binding, err
}

func (p *Pool) acquireNewLocked(ctx context.Context, s *sharedPool, nonce [24]byte, model string, r RouteRequest, allow map[string]bool, router *session.Router, legacy string, hasPrefix func([]RoutingState) bool) (*auth.Auth, Lease, session.Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, Lease{}, session.Lease{}, err
	}
	if err := p.SharedError(); err != nil {
		return nil, Lease{}, session.Lease{}, err
	}
	if r.Session == "" || !p.admission.Enabled || hasPrefix(p.routingStatesLocked(model, allow)) {
		return nil, Lease{}, session.Lease{}, nil
	}
	uid := p.firstRouteLocked(model, r, allow, time.Now())
	if uid == "" {
		return nil, Lease{}, session.Lease{}, nil
	}
	var tx *coordination.Tx
	if s != nil {
		tx = s.tx
	}
	binding, err := router.BindNewRoute(ctx, tx, r.Session, legacy, uid, func(u string) bool {
		e := p.byUID[u]
		return e != nil && (allow == nil || allow[u]) && e.healthyForModel(model, time.Now())
	})
	if err != nil || binding.UID == "" {
		return nil, Lease{}, session.Lease{}, err
	}
	// No fallible step between staging the binding and taking its slot.
	e := p.byUID[uid]
	p.markUsedLocked(e)
	var lease Lease
	if s != nil {
		lease = p.reserveSharedLocked(s, uid, r, true, nonce)
	} else {
		e.inFlight.Add(1)
		p.startRouteLocked(uid, r, time.Now())
	}
	return e.a, lease, binding, nil
}

package pool

import (
	"context"
	"time"

	"workbuddy2api/internal/auth"
)

// QueueAlternatives is request-local, never persisted in a ticket. Deadlines
// are absolute so notifications and authority contention cannot reset them.
// Only the original account has a queue position. Zero disables a tier.
type QueueAlternatives struct {
	Comparable           []QueueCandidate
	ComparableAt, ColdAt time.Time
	Sample               *QueueSample
}

// QueueSample describes the most recent registration check under the pool
// lock, including a full queue. It is never part of a shared ticket.
type QueueSample struct {
	UID                 string
	CheckedAt, Deadline time.Time
	Ahead, InFlight     int
}

func (s *QueueSample) record(ctx context.Context, uid string, ahead int, e *entry) {
	if s == nil {
		return
	}
	deadline, _ := ctx.Deadline()
	*s = QueueSample{UID: uid, CheckedAt: time.Now(), Deadline: deadline, Ahead: ahead, InFlight: int(e.inFlight.Load())}
}

type QueueCandidate struct {
	UID     string
	Related bool
}

// WaitForRoute returns an explicit lease in shared mode, just like
// WaitAcquireShared. All candidates are revalidated under the same lock as
// removal of the original ticket and acquisition of the actual slot.
func (p *Pool) WaitForRoute(ctx context.Context, uid, model string, maxPending, maxTotal int, route RouteRequest, tried, allow map[string]bool, alternatives QueueAlternatives, recheck ...func() (map[string]bool, error)) (*auth.Auth, Lease, error) {
	if route.NoAlternatives {
		alternatives = QueueAlternatives{Sample: alternatives.Sample}
	}
	if p.SharedEnabled() {
		return p.waitAcquireShared(ctx, uid, model, maxPending, maxTotal, route, tried, allow, sharedWaitStrategy{notices: true, fallback: time.Second, directIfReady: true, alternatives: alternatives}, recheck...)
	}
	a, err := p.waitLocalRoute(ctx, uid, model, maxPending, maxTotal, route, tried, allow, alternatives, recheck...)
	return a, Lease{}, err
}

// arm only for the next eligibility transition. Existing release notices and
// fallback ticks cover subsequent changes. Go 1.23+ discards stale timer events.
func (q QueueAlternatives) wake(now time.Time, timer **time.Timer) <-chan time.Time {
	at := q.ColdAt
	if q.ComparableAt.After(now) && (at.IsZero() || q.ComparableAt.Before(at)) {
		at = q.ComparableAt
	}
	if !at.After(now) {
		return nil
	}
	if *timer == nil {
		*timer = time.NewTimer(time.Until(at))
	} else {
		(*timer).Reset(time.Until(at))
	}
	return (*timer).C
}

// A switch must not consume another account's reserved slot or jump its
// waiters. Relatedness on the original account never transfers to a cold one.
func (p *Pool) queuedRouteLocked(uid, model string, w *slotWaiter, tried, allow map[string]bool, q QueueAlternatives, now time.Time) (string, RouteRequest) {
	route := w.route
	if p.nextWaiterLocked(uid, now) == w && (p.maxInFlight <= 0 || p.byUID[uid].inFlight.Load() < int64(p.maxInFlight)) {
		if turn := p.queueTurns[uid]; turn != nil {
			turn.tenant = route.Tenant
			turn.sessions[route.Tenant] = route.Session
			if p.hotRouteLocked(uid, route, now) {
				turn.hotBurst++
			} else {
				turn.hotBurst = 0
			}
		}
		return uid, route
	}
	if !q.ComparableAt.IsZero() && !now.Before(q.ComparableAt) {
		for _, c := range q.Comparable {
			route.Related = c.Related
			if c.UID != uid && p.readyRouteLocked(c.UID, model, tried, allow, now) && !p.reservedLocked(c.UID, route, now) && (!p.SharedEnabled() || p.byUID[c.UID].a.Snapshot().FilePath != "") {
				return c.UID, route
			}
		}
	}
	if !q.ColdAt.IsZero() && !now.Before(q.ColdAt) {
		route.Related = false
		return p.rankRouteLocked(model, route, tried, allow, now, true), route
	}
	return "", route
}

func (q QueueAlternatives) hasPendingSlot(p *Pool, model string, tried, allow map[string]bool, now time.Time) bool {
	if q.ComparableAt.After(now) {
		for _, c := range q.Comparable {
			if p.readyRouteLocked(c.UID, model, tried, allow, now) {
				return true
			}
		}
	}
	if q.ColdAt.After(now) {
		for uid := range p.byUID {
			if p.readyRouteLocked(uid, model, tried, allow, now) {
				return true
			}
		}
	}
	return false
}

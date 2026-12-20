package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
)

var errPinExhausted = errors.New("cache-bound account has exhausted credits")
var errPinUnavailable = errors.New("cache-bound account unavailable")
var errPinDeadline = errors.New("cache-bound account admission deadline exceeded")
var errNewCachePin = errors.New("protected prefix discovered during admission")
var errRiskHold = errors.New("WorkBuddy dispatch paused")

func (c *chatRoute) rememberPin(states []pool.RoutingState) {
	if c.pinnedUID != "" {
		for _, state := range states {
			if state.UID == c.pinnedUID {
				c.pinHint = state
				return
			}
		}
	}
}

func (c *chatRoute) pinExhausted(ctx context.Context, held *auth.Auth) (bool, error) {
	if c.pinnedUID == "" || held != nil && held.UID != c.pinnedUID {
		return false, nil
	}
	checkCtx, cancel := c.beforeSend(ctx)
	defer cancel()
	return c.h.cfg.Pool.ConfirmedExhaustionContext(checkCtx, c.pinnedUID, c.model, held)
}

// Temporarily opening selection does not restart the original pin budget.
func (c *chatRoute) hasPinBudget() bool {
	return c.pinnedUID != "" || c.exhaustedPin != ""
}

// A pin can be discovered on a later prefix check. Its clock always starts
// before the first pool read and is never restarted by a new ticket.
func (c *chatRoute) pinDeadline() time.Time {
	return c.started.Add(c.h.cacheRouter.Config().PinnedWaitTimeout)
}

func (c *chatRoute) pinExpired() bool {
	if !c.hasPinBudget() || time.Now().Before(c.pinDeadline()) {
		return false
	}
	c.queueReason = context.DeadlineExceeded.Error()
	c.reason = "cache_account_unavailable"
	return true
}

// Never pass this derived context to the HTTP request that owns the stream.
func (c *chatRoute) beforeSend(ctx context.Context) (context.Context, context.CancelFunc) {
	if !c.hasPinBudget() {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, c.pinDeadline())
}

func (c *chatRoute) authorize(r *http.Request, a *auth.Auth) error {
	if a == nil {
		return pool.ErrRouteScopeRevoked
	}
	ctx, cancel := c.beforeSend(r.Context())
	defer cancel()
	member := groups.RoutingMembership{UID: a.UID}
	scope, err := c.h.workBuddyScopeWithMembership(ctx, r, &member)
	if err != nil {
		return err
	}
	if scope != nil && !scope[a.UID] {
		return pool.ErrRouteScopeRevoked
	}
	ok, err := c.h.cfg.Pool.DispatchAllowedContext(ctx, a, c.model)
	if err != nil {
		return err
	}
	if !ok {
		confirmed, err := c.pinExhausted(ctx, a)
		if err != nil {
			return err
		}
		if confirmed {
			return errPinExhausted
		}
		return pool.ErrRouteScopeRevoked
	}
	if c.pinExpired() {
		return errPinDeadline
	}
	c.accountGroups = member.Groups
	return nil
}

func (c *chatRoute) rejectAdmission(w http.ResponseWriter, r *http.Request, st *chatStat, err error) {
	status, code, message := http.StatusServiceUnavailable, "routing_unavailable", "account routing is temporarily unavailable"
	switch {
	case r.Context().Err() != nil:
		status, code, message = http.StatusRequestTimeout, "request_cancelled", r.Context().Err().Error()
	case errors.Is(err, pool.ErrRouteScopeRevoked):
		rejectScope(w, st)
		return
	case errors.Is(err, errPinExhausted) || errors.Is(err, errPinUnavailable) || errors.Is(err, errPinDeadline) || errors.Is(err, context.DeadlineExceeded) && c.pinExpired():
		code, message = "cache_account_unavailable", "cache-bound account unavailable; no alternate account was used"
		if c.exhaustedPin != "" {
			message = "cache-bound account unavailable after credit exhaustion"
		}
	}
	st.status = status
	setRequestError(st, code, message)
	writeOpenAIError(w, status, code, message)
}

type outputRanking struct {
	uid     string
	ms      int64
	samples int
}

// Observational only. It runs after a successful direct claim, outside any
// pool/session transaction, using only the snapshot that informed that claim.
func (c *chatRoute) compareOutput(chosen string, plans []cacheroute.Plan, states []pool.RoutingState) {
	if !c.stream || len(states) < 2 || c.pinnedUID != "" {
		return
	}
	if plans == nil {
		// A new session without any prefix has equal cache coverage on
		// every eligible candidate. Do not compare custom policy tiers.
		plans = make([]cacheroute.Plan, 0, len(states))
		for _, state := range states {
			if state.Healthy && !state.Unattached && state.Waiting == 0 && (state.Limit <= 0 || state.InFlight < state.Limit) {
				plans = append(plans, cacheroute.Plan{UID: state.UID})
			}
		}
	}
	c.firstRank.uid, c.firstRank.ms, c.firstRank.samples = c.h.cacheRouter.ShadowFirstOutput(c.model, chosen, plans, states)
}

func (c *chatRoute) admissionLogFields() string {
	r := c.h.cacheRouter
	out := fmt.Sprintf(" entry_best_cache=%d strongest_cache=%d primary_cache=%d eligible_accounts=%d pinned=%t", c.entryBest, c.strongest, c.primaryEstimate, c.eligible, c.hasPinBudget())
	if q := c.queueSample; !q.CheckedAt.IsZero() {
		out += fmt.Sprintf(" queue_target_hash=%s pre_queue_ms=%d queue_ahead=%d queue_active=%d queue_deadline_ms=%d", r.Hash(q.UID), stageMillis(c.started, q.CheckedAt), q.Ahead, q.InFlight, stageMillis(c.started, q.Deadline))
	}
	if !c.released.IsZero() {
		out += fmt.Sprintf(" slot_released_unix_ms=%d", c.released.UnixMilli())
	}
	if c.pinnedUID != "" {
		out += fmt.Sprintf(" pin_hash=%s pin_budget_ms=%d pin_inflight=%d pin_waiters=%d", r.Hash(c.pinnedUID), r.Config().PinnedWaitTimeout.Milliseconds(), c.pinHint.InFlight, c.pinHint.Waiting)
	}
	if c.exhaustedPin != "" {
		out += " exhausted_pin_hash=" + r.Hash(c.exhaustedPin)
	}
	if c.firstRank.uid != "" {
		out += fmt.Sprintf(" time_shadow_hash=%s time_shadow_ms=%d time_shadow_samples=%d", r.Hash(c.firstRank.uid), c.firstRank.ms, c.firstRank.samples)
	}
	return out
}

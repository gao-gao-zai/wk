package server

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

const (
	restrictionWaveWindow = 15 * time.Minute
	restrictionCalmReset  = 30 * time.Minute
	restrictionHoldBase   = 30 * time.Second
	restrictionHoldMax    = 10 * time.Minute
	wafIPWindow           = 60 * time.Second
)

func restrictionThreshold(healthy int) int { return max(2, healthy/10) }

type restrictionState struct {
	hits   map[string]time.Time
	until  time.Time
	last   time.Time
	streak int
}

// These gates are local to this Handler. Overlap processes do not share their
// windows; the pool's existing shared account state remains authoritative.
type restrictionGate struct {
	mu sync.Mutex
	m  map[string]*restrictionState
}

func (g *restrictionGate) note(region, uid string, hold time.Duration, healthy int) bool {
	return g.noteAt(region, uid, hold, healthy, time.Now())
}

func (g *restrictionGate) noteAt(region, uid string, hold time.Duration, healthy int, now time.Time) bool {
	if hold <= 0 || uid == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]*restrictionState{}
	}
	st := g.m[region]
	if st == nil {
		st = &restrictionState{hits: map[string]time.Time{}}
		g.m[region] = st
	}
	// A new restriction resets the calm interval even if the wave has not yet
	// reached the threshold. A pause never extends because of in-flight errors.
	if !st.last.IsZero() && now.Sub(st.last) >= restrictionCalmReset {
		st.streak = 0
		st.hits = map[string]time.Time{}
	}
	st.last = now
	if now.Before(st.until) {
		return true
	}
	for account, at := range st.hits {
		if now.Sub(at) >= restrictionWaveWindow {
			delete(st.hits, account)
		}
	}
	st.hits[uid] = now
	if len(st.hits) < restrictionThreshold(healthy) {
		return false
	}
	st.streak++
	pause := restrictionHoldBase
	for i := 1; i < st.streak && pause < restrictionHoldMax; i++ {
		pause *= 2
	}
	pause = min(pause, restrictionHoldMax, hold)
	st.until = now.Add(pause)
	st.hits = map[string]time.Time{}
	return true
}

// Skip a serialized full-pool read when no region is paused. The chosen
// account still goes through the risk gate before refresh and dispatch.
func (g *restrictionGate) active(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, st := range g.m {
		if now.Before(st.until) {
			return true
		}
	}
	return false
}

func (g *restrictionGate) remaining(region string) time.Duration {
	return g.remainingAt(region, time.Now())
}

func (g *restrictionGate) remainingAt(region string, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.m[region]; st != nil && now.Before(st.until) {
		return st.until.Sub(now)
	}
	return 0
}

type wafIPGate struct {
	mu    sync.Mutex
	hits  map[string]time.Time
	until time.Time
}

func (g *wafIPGate) noteWAF(uid string) bool { return g.noteAt(uid, time.Now()) }

func (g *wafIPGate) noteAt(uid string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.until) {
		return true
	}
	if uid == "" {
		return false
	}
	if g.hits == nil {
		g.hits = map[string]time.Time{}
	}
	for account, at := range g.hits {
		if now.Sub(at) >= wafIPWindow {
			delete(g.hits, account)
		}
	}
	g.hits[uid] = now
	if len(g.hits) < 2 {
		return false
	}
	g.until = now.Add(wafIPWindow)
	g.hits = map[string]time.Time{}
	return true
}

func (g *wafIPGate) remaining() time.Duration { return g.remainingAt(time.Now()) }

func (g *wafIPGate) remainingAt(now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.until) {
		return g.until.Sub(now)
	}
	return 0
}

func (h *Handler) waitWAFRetry(ctx context.Context) error {
	if h.wafRetryWait != nil {
		return h.wafRetryWait(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A single bounded request retry, separate from background scheduling.
	delay := 500*time.Millisecond + time.Duration(rand.IntN(251)-125)*time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (h *Handler) regionHealthy(region string) int {
	if h.cfg.Pool == nil {
		return 0
	}
	healthy := 0
	for _, account := range h.cfg.Pool.List() {
		if account.Region == region && !account.Disabled && !account.Cooling {
			healthy++
		}
	}
	return healthy
}

func (h *Handler) noteAccountRestriction(account *auth.Auth, body string, healthy int) bool {
	if !upstream.IsAccountRestriction(body) {
		return false
	}
	h.restrictions.note(account.Region(), account.UID, h.cfg.RestrictionHold, healthy)
	return true
}

// workBuddyDispatchAllow filters paused regions without disclosing other
// groups' account state. An unpaused region can continue serving independently.
func (h *Handler) workBuddyDispatchAllow(ctx context.Context, allow map[string]bool) (map[string]bool, time.Duration, string, error) {
	if remaining := h.waf.remaining(); remaining > 0 {
		return allow, remaining, "upstream_waf_hold", nil
	}
	if h.cfg.RestrictionHold <= 0 || h.cfg.Pool == nil || !h.restrictions.active(time.Now()) {
		return allow, 0, "", ctx.Err()
	}
	accounts, err := h.cfg.Pool.RoutingAccounts(ctx, allow)
	if err != nil {
		return nil, 0, "", err
	}
	var blocked time.Duration
	filtered := map[string]bool{}
	servable := false
	for _, account := range accounts {
		if remaining := h.restrictions.remaining(account.Region); remaining > 0 {
			if blocked == 0 || remaining < blocked {
				blocked = remaining
			}
			continue
		}
		filtered[account.UID] = true
		if !account.Disabled && !account.Cooling {
			servable = true
		}
	}
	if blocked == 0 {
		return allow, 0, "", nil
	}
	if !servable {
		return filtered, blocked, "upstream_restriction_hold", nil
	}
	return filtered, 0, "", nil
}

func writeChatRiskHold(w http.ResponseWriter, st *chatStat, remaining time.Duration, code string) {
	seconds := max(1, int((remaining+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	message := "upstream protection is temporarily pausing chat dispatch; retry after the indicated delay"
	writeOpenAIError(w, http.StatusServiceUnavailable, code, message)
	st.status = http.StatusServiceUnavailable
	setRequestError(st, code, message)
}

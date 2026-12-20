package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/session"
)

// This is a cache-token threshold, independent of timeout and prefill speed.
const noSwitchAbove = 24_400

type chatRoute struct {
	h                  *Handler
	key, source, model string
	legacyKey          string
	firstPending       bool
	lease              session.Lease
	pinnedUID          string // request-scoped, survives scope rechecks and retries
	exhaustedPin       string // only the matching pin can be replaced
	started            time.Time
	pinHint            pool.RoutingState
	strongest          int
	entryBest          int
	primaryEstimate    int
	eligible           int
	stream             bool
	queueSample        pool.QueueSample
	released           time.Time
	firstRank          outputRanking
	accountGroups      []string
	trace              cacheroute.Trace
	wait               time.Duration
	predicted          int
	reason, shadowUID  string
	queueReason        string
	switchResult       string
	anthropicAffinity  *anthropicAffinity
	cacheKnown         bool
	tenant             string
	authorityErr       error
	poolLeases         map[string]pool.Lease
	recheck            func() (map[string]bool, error)
}

func (c *chatRoute) admissionEnabled() bool {
	return c.h.cacheRouter != nil && !c.h.cacheRouter.Config().Shadow
}
func (c *chatRoute) request(related bool) pool.RouteRequest {
	return pool.RouteRequest{Tenant: c.tenant, Session: c.key, Prefix: c.trace.Root, Related: related, NoAlternatives: c.pinnedUID != "", CreditReplacement: c.exhaustedPin != ""}
}
func (c *chatRoute) pickUID(ctx context.Context, uid string, related bool, tried, allow map[string]bool) *auth.Auth {
	if c.authorityErr != nil {
		return nil
	}
	if c.hasPinBudget() {
		claimCtx, cancel := c.beforeSend(ctx)
		defer cancel()
		if p := c.h.cfg.Pool; !p.SharedEnabled() {
			a, err := p.PickAndAcquireByUIDForRouteContext(claimCtx, uid, c.model, c.request(related), tried, allow)
			c.authorityErr = err
			return a
		}
		ctx = claimCtx
	}
	if p := c.h.cfg.Pool; p.SharedEnabled() {
		a, l, err := p.AcquireSharedContext(ctx, c.model, c.request(related), tried, allow, uid, c.admissionEnabled())
		c.authorityErr = err
		if a != nil {
			if c.poolLeases == nil {
				c.poolLeases = map[string]pool.Lease{}
			}
			c.poolLeases[a.UID] = l
		}
		return a
	}
	if c.admissionEnabled() {
		return c.h.cfg.Pool.PickAndAcquireByUIDForRoute(uid, c.model, c.request(related), tried, allow)
	}
	return c.h.cfg.Pool.PickAndAcquireByUIDForModel(uid, c.model)
}
func (c *chatRoute) release(uid string) (err error) {
	defer func() {
		if err == nil {
			c.released = time.Now()
		}
	}()
	if p := c.h.cfg.Pool; p.SharedEnabled() {
		if l, ok := c.poolLeases[uid]; ok {
			delete(c.poolLeases, uid)
			if err := p.ReleaseLease(l); err != nil {
				c.authorityErr = err
				log.Printf("[cache_route] shared lease release failed")
				return err
			}
			return nil
		}
		return errors.New("request has no matching shared lease")
	}
	if c.admissionEnabled() {
		return c.h.cfg.Pool.ReleaseRouteChecked(uid, c.request(false))
	}
	return c.h.cfg.Pool.ReleaseChecked(uid)
}

func routeNamespace(r *http.Request) string {
	s := scopeFromRequest(r)
	if s.kind == "playground" {
		return fmt.Sprintf("%q/%q/%q/%q", s.kind, s.group, s.keyID, s.accountUID)
	}
	return fmt.Sprintf("%q/%q/%q", s.kind, s.group, s.keyID)
}

func (h *Handler) beginResolvedChatRoute(r *http.Request, identity session.Identity, model string, doc map[string]any, allow map[string]bool) *chatRoute {
	return h.beginChatRouteAt(time.Now(), r, identity, model, doc, allow)
}

func (h *Handler) beginChatRouteAt(started time.Time, r *http.Request, identity session.Identity, model string, doc map[string]any, allow map[string]bool) *chatRoute {
	c := &chatRoute{started: started, h: h, source: identity.Source, model: model, reason: "rotation", primaryEstimate: -1}
	c.stream, _ = doc["stream"].(bool)
	c.anthropicAffinity, _ = r.Context().Value(anthropicAffinityKey{}).(*anthropicAffinity)
	preferred := ""
	// The pin decision itself requires a scoped snapshot. Even that first
	// read must respect cancellation and the outer limit.
	readCtx, cancelRead := context.WithDeadline(r.Context(), started.Add(cacheroute.MaxPinnedWait))
	states, readErr := h.cfg.Pool.RoutingStatesContext(readCtx, model, allow)
	cancelRead()
	if c.authorityErr = readErr; c.authorityErr != nil {
		return c
	}
	for _, state := range states {
		if state.Healthy && !state.Unattached {
			c.eligible++
		}
	}
	if h.cacheRouter != nil {
		c.tenant = h.cacheRouter.Hash(routeNamespace(r))
		c.trace = h.cacheRouter.Build(routeNamespace(r), model, doc)
		if c.admissionEnabled() {
			plans, best := h.cacheRouter.PlansWithBest("", c.trace, states, nil)
			c.strongest = best.CacheTokens
			c.entryBest = best.CacheTokens
			if best.CacheTokens > noSwitchAbove {
				preferred, c.pinnedUID = best.UID, best.UID
			} else if len(plans) > 0 {
				preferred = plans[0].UID
			}
		}
	}
	if identity.Empty() || h.cfg.Session == nil || identity.Source == "prefix" && (h.cacheRouter == nil || h.cacheRouter.Config().Shadow) {
		c.rememberPin(states)
		return c
	}
	c.key = identity.AccountKey(model)
	c.legacyKey = identity.LegacyRaw()
	if identity.Source == "prefix" {
		c.legacyKey = session.ScopedKey(routeNamespace(r), model, "prefix:"+c.trace.Root)
	}
	c.resolveBinding(r.Context(), states, allow, preferred, true)
	return c
}

func (c *chatRoute) resolveBinding(ctx context.Context, states []pool.RoutingState, allow map[string]bool, preferred string, deferNew bool) {
	h := c.h
	warm := preferred != ""
	if !warm {
		current, legacy, err := h.cfg.Session.LookupRoute(ctx, c.key, c.legacyKey)
		if err != nil {
			c.authorityErr = err
			return
		}
		valid := false
		for _, state := range states {
			if state.Healthy && (state.UID == current.UID || state.UID == legacy.UID) {
				valid = true
				if state.UID == legacy.UID {
					preferred = legacy.UID
				}
				break
			}
		}
		if !valid && c.admissionEnabled() && !h.cacheRouter.Config().ProtectionDisabled {
			if deferNew {
				c.firstPending = true
				return
			}
			preferred = h.cfg.Pool.RecommendRoute(c.model, c.request(false), nil, allow)
		}
	}
	var healthy, available []string
	for _, s := range states {
		if s.Healthy {
			healthy = append(healthy, s.UID)
			if s.Waiting == 0 && (s.Limit <= 0 || s.InFlight < s.Limit) {
				available = append(available, s.UID)
			}
		}
	}
	sort.Strings(healthy)
	sort.Strings(available)
	if c.pinnedUID != "" {
		resolveCtx, cancel := c.beforeSend(ctx)
		defer cancel()
		c.lease, _, c.authorityErr = h.cfg.Session.ResolvePinnedRoute(resolveCtx, c.key, c.legacyKey, allow, c.pinnedUID, healthy)
	} else if warm {
		c.lease, _, c.authorityErr = h.cfg.Session.ResolvePreferredRoute(ctx, c.key, c.legacyKey, allow, preferred, healthy, available)
	} else {
		c.lease, _, c.authorityErr = h.cfg.Session.ResolveLeaseWithCandidatesChecked(c.key, allow, preferred, healthy, available)
	}
	if c.pinnedUID != "" && c.lease.UID != "" {
		// The existing authorized, healthy binding wins over a faster prefix match.
		c.pinnedUID = c.lease.UID
	}
	c.rememberPin(states)
	if c.lease.UID != "" && h.cacheRouter != nil {
		c.primaryEstimate = h.cacheRouter.EstimatePrefix(c.lease.UID, c.trace)
	}
}

// A prefix can appear while waiting for admission. Preserve the strongest
// match before the shortlist is truncated, just like initial route planning.
func (c *chatRoute) acquireFirst(ctx context.Context, allow map[string]bool) (*auth.Auth, error) {
	c.firstPending = false
	p := c.h.cfg.Pool
	var preferred string
	var candidates []pool.RoutingState
	a, lease, binding, err := p.AcquireNewRoute(ctx, c.model, c.request(false), allow, c.h.cfg.Session, c.legacyKey, func(states []pool.RoutingState) bool {
		plans, best := c.h.cacheRouter.PlansWithBest("", c.trace, states, nil)
		c.strongest = max(c.strongest, best.CacheTokens)
		candidates = states
		if best.CacheTokens > noSwitchAbove {
			preferred, c.pinnedUID = best.UID, best.UID
		} else if len(plans) > 0 {
			preferred = plans[0].UID
		}
		return preferred != ""
	})
	if err != nil {
		return nil, err
	}
	if a != nil {
		c.lease, c.reason = binding, "primary"
		if p.SharedEnabled() {
			c.poolLeases = map[string]pool.Lease{a.UID: lease}
		}
		if err := ctx.Err(); err != nil {
			c.releaseBeforeDispatch(ctx, a.UID)
			return nil, err
		}
		c.compareOutput(a.UID, nil, candidates)
		return a, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Another request may have created this binding or filled the pool.
	// Keep normal sticky routing, per-account queues and switch budgets.
	readCtx, cancelRead := c.beforeSend(ctx)
	states, err := p.RoutingStatesContext(readCtx, c.model, allow)
	cancelRead()
	if err != nil {
		return nil, err
	}
	c.resolveBinding(ctx, states, allow, preferred, false)
	return nil, c.authorityErr
}

func (c *chatRoute) acquire(ctx context.Context, tried, allow map[string]bool) (*auth.Auth, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.authorityErr != nil {
			inference.FromContext(ctx).RecordAdmissionError(c.authorityErr)
			if errors.Is(c.authorityErr, context.DeadlineExceeded) && c.pinExpired() {
				return nil, nil
			}
			return nil, c.authorityErr
		}
		if c.pinExpired() {
			return nil, nil
		}
		if c.recheck != nil {
			latest, err := c.recheck()
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && c.pinExpired() {
					return nil, ctx.Err()
				}
				return nil, err
			}
			allow = latest
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.pinExpired() {
			return nil, nil
		}
		if c.exhaustedPin != "" && c.exhaustedPin == c.pinnedUID {
			if tried == nil {
				tried = make(map[string]bool)
			}
			tried[c.exhaustedPin] = true
			// Reuse normal prefix selection, soft reservations and wait
			// gradients. A new large match is protected by routePlans.
			c.pinnedUID, c.pinHint = "", pool.RoutingState{}
		}
		acct, err := c.acquireOnce(ctx, tried, allow)
		if errors.Is(err, errNewCachePin) || errors.Is(err, errPinExhausted) {
			continue
		}
		if err != nil {
			inference.FromContext(ctx).RecordAdmissionError(err)
			if errors.Is(err, context.DeadlineExceeded) && c.pinExpired() {
				return nil, ctx.Err()
			}
		}
		if err == nil && c.pinExpired() {
			if acct != nil {
				c.releaseBeforeDispatch(ctx, acct.UID)
			}
			return nil, ctx.Err()
		}
		if acct != nil {
			c.released = time.Time{}
		}
		if !errors.Is(err, pool.ErrRouteScopeChanged) {
			return acct, err
		}
		// The old ticket has been removed. Recompute candidates with current
		// grants without resetting c.wait or consuming an inference attempt.
	}
}

// Resolve the pin before cost-based selection. Never widen the caller's
// authorization scope or clear tried to make a protected account available.
func (c *chatRoute) routePlans(states []pool.RoutingState, tried map[string]bool) []cacheroute.Plan {
	r := c.h.cacheRouter
	if c.pinnedUID == "" {
		if c.exhaustedPin != "" {
			for i := range states {
				if states[i].Unattached {
					states[i].Healthy = false
				}
			}
		}
		plans, best := r.PlansWithBest(c.lease.UID, c.trace, states, tried)
		c.strongest = max(c.strongest, best.CacheTokens)
		if !c.admissionEnabled() || best.CacheTokens <= noSwitchAbove {
			return plans
		}
		c.pinnedUID = best.UID
		for _, state := range states {
			if state.UID == c.lease.UID && state.Healthy && !tried[state.UID] {
				c.pinnedUID = c.lease.UID
				break
			}
		}
		c.rememberPin(states)
	}
	for i, state := range states {
		if state.UID == c.pinnedUID {
			return r.Plans(c.pinnedUID, c.trace, states[i:i+1], tried)
		}
	}
	return nil
}

func (c *chatRoute) candidateStates(ctx context.Context, allow map[string]bool) ([]pool.RoutingState, error) {
	p := c.h.cfg.Pool
	if c.exhaustedPin != "" {
		return p.RoutingStatesContext(ctx, c.model, allow)
	}
	states := p.RoutingStates(c.model, allow)
	return states, p.SharedError()
}

func (c *chatRoute) acquireOnce(ctx context.Context, tried, allow map[string]bool) (*auth.Auth, error) {
	if c.authorityErr != nil {
		return nil, c.authorityErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.exhaustedPin != "" {
		var cancel context.CancelFunc
		ctx, cancel = c.beforeSend(ctx)
		defer cancel()
	}
	if c.firstPending {
		if len(tried) == 0 {
			if a, err := c.acquireFirst(ctx, allow); a != nil || err != nil {
				return a, err
			}
		} else {
			c.firstPending = false
		}
	}
	p := c.h.cfg.Pool
	c.firstRank = outputRanking{}
	var states []pool.RoutingState
	if c.pinnedUID != "" && c.pinHint.UID == c.pinnedUID {
		// The hint only chooses direct vs queued admission. Both paths
		// revalidate the target under the authoritative reservation lock.
		if tried[c.pinnedUID] || allow != nil && !allow[c.pinnedUID] {
			return nil, nil
		}
		states = []pool.RoutingState{c.pinHint}
	} else {
		var err error
		states, err = c.candidateStates(ctx, allow)
		if err != nil {
			return nil, err
		}
	}
	var acct *auth.Auth
	queuedPrimaryHealthy := false
	c.predicted = 0
	if c.h.cacheRouter != nil {
		cfg := c.h.cacheRouter.Config()
		plans := c.routePlans(states, tried)
		if c.pinnedUID != "" && len(plans) == 0 {
			return nil, nil
		}
		if len(plans) > 0 {
			plan := plans[0]
			if cfg.Shadow {
				c.shadowUID = plan.UID
			} else {
				remaining := cfg.WaitTimeout - c.wait
				if c.exhaustedPin != "" {
					remaining = min(remaining, time.Until(c.pinDeadline()))
				}
				if c.pinnedUID != "" {
					remaining = time.Until(c.pinDeadline())
					if remaining <= 0 {
						c.pinExpired()
						return nil, nil
					}
				}
				// A comparably warm ready candidate can bypass a predicted
				// wait that exceeds the remaining queue budget.
				if plan.QueueSeconds > remaining.Seconds() {
					for _, other := range plans {
						if other.QueueSeconds == 0 {
							plan = other
							break
						}
					}
				}
				// A busy shared plan would otherwise take the authority lock twice:
				// first to fail a preferred pick, then to register. The queue transaction
				// also grants immediately if the slot became free in the meantime.
				if !p.SharedEnabled() || remaining <= 0 || plan.QueueSeconds <= 0 {
					acct = c.pickUID(ctx, plan.UID, plan.CacheTokens >= 512, tried, allow)
				}
				usedAlternate := false
				if c.authorityErr != nil {
					return nil, c.authorityErr
				}
				if acct != nil && c.pinnedUID == "" && len(tried) == 0 && c.wait == 0 {
					c.compareOutput(acct.UID, plans, states)
				}
				if acct == nil && remaining > 0 {
					start := time.Now()
					deadline := start.Add(remaining)
					var alternatives pool.QueueAlternatives
					if c.pinnedUID == "" {
						alternatives = queueAlternatives(start, remaining, plan, plans, cfg, states, tried)
					} else {
						deadline = c.pinDeadline()
					}
					waitCtx, cancel := context.WithDeadline(ctx, deadline)
					alternatives.Sample = &c.queueSample
					var lease pool.Lease
					var waitErr error
					acct, lease, waitErr = p.WaitForRoute(waitCtx, plan.UID, c.model, cfg.MaxPending, cfg.MaxPendingTotal, c.request(plan.CacheTokens >= 512), tried, allow, alternatives, c.recheck)
					if acct != nil && p.SharedEnabled() {
						if c.poolLeases == nil {
							c.poolLeases = map[string]pool.Lease{}
						}
						c.poolLeases[acct.UID] = lease
					}
					if waitErr != nil {
						// A wait timeout may continue with another candidate. Retain the
						// previous lease's cleanup evidence even if that candidate succeeds.
						inference.FromContext(ctx).RecordAdmissionError(waitErr)
						c.queueReason = waitErr.Error()
					} else if acct != nil && acct.UID != plan.UID {
						// Both queue implementations checked the target's health
						// and eligibility in the transaction granting the switch.
						// A healthy primary changes only on confirmed success.
						queuedPrimaryHealthy = plan.UID == c.lease.UID
						usedAlternate = true
						c.queueReason = "early_cold_switch"
						c.reason = "availability_fallback"
						for _, other := range plans {
							if other.UID == acct.UID {
								c.predicted = other.CacheTokens
								c.queueReason = "early_warm_switch"
								c.reason = "warm_switch"
								break
							}
						}
					} else {
						c.queueReason = "slot_released"
					}
					c.wait += time.Since(start)
					cancel()
					if err := p.SharedError(); err != nil {
						if acct != nil {
							c.releaseBeforeDispatch(ctx, acct.UID)
						}
						return nil, err
					}
					if errors.Is(waitErr, pool.ErrRouteScopeChanged) || errors.Is(waitErr, pool.ErrRouteScopeRevoked) || errors.Is(waitErr, groups.ErrAuthority) || errors.Is(waitErr, errRiskHold) {
						return nil, waitErr
					}
					if err := ctx.Err(); err != nil {
						if acct != nil {
							c.releaseBeforeDispatch(ctx, acct.UID)
						}
						return nil, err
					}
					if c.pinnedUID != "" && errors.Is(waitErr, pool.ErrAccountUnavailable) {
						confirmed, err := c.pinExhausted(ctx, nil)
						if err != nil {
							return nil, err
						}
						if confirmed {
							c.exhaustedPin = c.pinnedUID
							return nil, errPinExhausted
						}
					}
					// A concurrent completion may have established a large
					// prefix while the ticket was queued. A suggested alternate
					// must never escape such a pin, even on a later retry.
					// A successful grant already checked health and capacity.
					// Avoid another shared transaction when the local prefix
					// index proves there is no possible pin. Failed grants still
					// need fresh candidates before an ordinary fallback.
					if c.pinnedUID == "" && (acct == nil || c.h.cacheRouter.MayPin(c.trace, noSwitchAbove)) {
						var readErr error
						states, readErr = p.RoutingStatesContext(ctx, c.model, allow)
						if readErr != nil {
							if acct != nil {
								c.releaseBeforeDispatch(ctx, acct.UID)
							}
							return nil, readErr
						}
						plans = c.routePlans(states, tried)
						if c.pinnedUID != "" {
							if acct == nil || acct.UID != c.pinnedUID {
								if acct != nil {
									c.releaseBeforeDispatch(ctx, acct.UID)
									if c.authorityErr != nil {
										return nil, c.authorityErr
									}
								}
								c.queueReason = "prefix_pinned"
								return nil, errNewCachePin
							}
							if len(plans) > 0 {
								plan = plans[0]
								usedAlternate = false
							}
						}
					}
				}
				if acct != nil && !usedAlternate {
					c.predicted = plan.CacheTokens
					c.reason = "prefix"
					if acct.UID == c.lease.UID {
						c.reason = "primary"
					}
				} else if acct == nil && c.pinnedUID != "" {
					c.predicted = plan.CacheTokens
					c.reason = "cache_account_unavailable"
					return nil, nil
				} else if acct == nil {
					// Budget exhausted/queue full: reconsider warm accounts
					// before permitting a cold availability fallback.
					if remaining <= 0 {
						fresh, err := c.candidateStates(ctx, allow)
						if err != nil {
							return nil, err
						}
						plans = c.routePlans(fresh, tried)
						if c.pinnedUID != "" {
							return nil, errNewCachePin
						}
					}
					for _, other := range plans {
						if acct = c.pickUID(ctx, other.UID, other.CacheTokens >= 512, tried, allow); acct != nil {
							c.predicted = other.CacheTokens
							c.reason = "warm_switch"
							break
						}
					}
				}
			}
		}
	}
	if acct == nil && c.lease.UID != "" && !tried[c.lease.UID] && (allow == nil || allow[c.lease.UID]) {
		acct = c.pickUID(ctx, c.lease.UID, false, tried, allow)
		if acct != nil {
			c.reason = "primary"
		}
	}
	if acct == nil {
		if c.authorityErr != nil {
			return nil, c.authorityErr
		}
		useRoute := c.admissionEnabled() && !c.h.cacheRouter.Config().ProtectionDisabled
		if p.SharedEnabled() {
			var lease pool.Lease
			if c.exhaustedPin != "" {
				acct, lease, c.authorityErr = p.AcquireSharedContext(ctx, c.model, c.request(false), tried, allow, "", useRoute)
			} else {
				acct, lease, c.authorityErr = p.AcquireShared(c.model, c.request(false), tried, allow, "", useRoute)
			}
			if acct != nil {
				if c.poolLeases == nil {
					c.poolLeases = map[string]pool.Lease{}
				}
				c.poolLeases[acct.UID] = lease
			}
		} else if c.exhaustedPin != "" {
			acct, c.authorityErr = p.AcquireLocalReplacement(ctx, c.model, c.request(false), tried, allow, useRoute)
		} else if useRoute {
			acct = p.PickAndAcquireRoute(c.model, c.request(false), tried, allow)
		} else {
			acct = p.PickAndAcquireForModelAllow(c.model, tried, allow)
		}
		if acct != nil {
			c.reason = "availability_fallback"
		}
	}
	if acct == nil {
		return nil, c.authorityErr
	}
	if err := ctx.Err(); err != nil {
		c.releaseBeforeDispatch(ctx, acct.UID)
		return nil, err
	}
	// Once admitted, the replacement is protected too. Another refusal
	// cannot cause an arbitrary third dispatch or publish a new binding.
	if c.exhaustedPin != "" && c.pinnedUID == "" {
		c.pinnedUID = acct.UID
		c.rememberPin(states)
	}
	// A credit replacement must complete before it can publish a new binding.
	if c.exhaustedPin == "" && !queuedPrimaryHealthy && c.key != "" && c.lease.UID != "" && acct.UID != c.lease.UID {
		healthy := p.HealthyForModel(c.lease.UID, c.model) && (allow == nil || allow[c.lease.UID])
		if err := p.SharedError(); err != nil {
			c.releaseBeforeDispatch(ctx, acct.UID)
			return nil, err
		}
		if !healthy {
			lease, ok, err := c.h.cfg.Session.ReplaceIfCurrentChecked(c.key, c.lease, acct.UID)
			if err != nil {
				c.releaseBeforeDispatch(ctx, acct.UID)
				return nil, err
			}
			if ok {
				c.lease = lease
				c.reason = "primary_unavailable"
			}
		} else if c.reason == "prefix" {
			c.reason = "warm_switch"
		}
	}
	if err := p.SharedError(); err != nil {
		c.releaseBeforeDispatch(ctx, acct.UID)
		return nil, err
	}
	return acct, nil
}

// This lease never reached the attempt owner. Report its cleanup here.
func (c *chatRoute) releaseBeforeDispatch(ctx context.Context, uid string) {
	result := inference.Confirmed
	if err := c.release(uid); err != nil {
		result = inference.Unknown
	}
	inference.FromContext(ctx).RecordAccounting(inference.NotApplicable, result)
}

func (c *chatRoute) success(st *chatStat, sent time.Time, cacheKnown bool) {
	c.cacheKnown = cacheKnown
	if c.admissionEnabled() {
		c.h.cfg.Pool.NoteRouteSuccess(st.uid, c.request(false), time.Since(sent))
	}
	if c.h.cfg.Session != nil && c.key != "" {
		if c.lease.UID == "" {
			c.lease, _ = c.h.cfg.Session.BindIfAbsent(c.key, st.uid)
		} else if st.uid == c.lease.UID {
			c.h.cfg.Session.TouchIfCurrent(c.key, c.lease)
		} else if st.mode == "stream" && !st.streamSwitchOK {
			// Raw forwarding can return nil on an error frame or a truncated
			// stream. A locally synthesized [DONE] cannot confirm completion.
			c.switchResult = "unconfirmed"
		} else if st.uid != "" {
			if c.anthropicAffinity != nil {
				uid := st.uid
				c.anthropicAffinity.finishSwitch = func(confirmed bool) string {
					if !confirmed {
						return "unconfirmed"
					}
					return c.switchPrimary(uid)
				}
			} else {
				c.switchResult = c.switchPrimary(st.uid)
			}
		}
	}
	if c.h.cacheRouter != nil {
		// TTFB includes normalization and queue time; remove pre-send time
		// before estimating upstream prefill throughput.
		first := st.ttfb - sent.Sub(st.start)
		if first < 0 {
			first = 0
		}
		c.h.cacheRouter.Observe(st.uid, c.trace, st.inputTokens, st.cacheRead, c.predicted, cacheKnown, first, time.Since(sent))
	}
}

func (c *chatRoute) switchPrimary(uid string) string {
	// Keep the dispatch lease for logging. Only the first successful switch
	// from this generation may publish a new primary.
	_, changed, err := c.h.cfg.Session.ReplaceIfCurrentChecked(c.key, c.lease, uid)
	switch {
	case err != nil:
		// The response has already been sent. Never retry the model call.
		log.Printf("[cache_route] primary switch failed: %T", err)
		return "error"
	case changed:
		return "switched"
	default:
		return "stale"
	}
}

func (c *chatRoute) log(st *chatStat) {
	st.queueWait = c.wait
	if c.h.cacheRouter == nil {
		return
	}
	var active, hot int
	if st.uid != "" && st.upstreamAttempts > 0 {
		active, hot = c.h.cfg.Pool.RouteActivity(st.uid)
	}
	hash := c.lease.Hash
	if hash == "" {
		hash = c.trace.Root
	}
	// Sample activity only after the accounting/release path. A failed
	// admission without a send needs no extra coordination read.
	logResult := func(result string) {
		const format = "[cache_route] response_id=%q key_source=%s key_hash=%s primary_hash=%s account_hash=%s binding_version=%d reason=%s shadow_account_hash=%s predicted_cache=%d actual_cache=%d cache_known=%t input_tokens=%d queue_ms=%d queue_result=%q active_sessions=%d hot_sessions=%d status=%d%s switch_result=%q"
		log.Printf(format+"%s", st.id, c.source, hash, c.h.cacheRouter.Hash(c.lease.UID), c.h.cacheRouter.Hash(st.uid), c.lease.Version, c.reason, c.h.cacheRouter.Hash(c.shadowUID), c.predicted, st.cacheRead, c.cacheKnown, st.inputTokens, c.wait.Milliseconds(), c.queueReason, active, hot, st.status, st.workBuddyTiming.logFields(st.start), result, c.admissionLogFields())
	}
	if a := c.anthropicAffinity; a != nil && a.finishSwitch != nil {
		a.logSwitch = logResult
		return
	}
	logResult(c.switchResult)
}

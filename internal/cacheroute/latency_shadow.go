package cacheroute

import (
	"container/list"
	"sync"
	"time"

	"workbuddy2api/internal/pool"
)

const (
	firstOutputWindow        = 10 * time.Minute
	firstOutputMinSamples    = 5
	firstOutputSamplesPerKey = 64
	firstOutputMaxKeys       = 2048
	firstOutputMaxCacheLoss  = 0.10
)

type firstOutputKey struct {
	uid, model string
}

type firstOutputSample struct {
	at       time.Time
	duration time.Duration
}

type firstOutputSeries struct {
	key     firstOutputKey
	last    time.Time
	samples [firstOutputSamplesPerKey]firstOutputSample
	next    int
	count   int
}

type firstOutputHistory struct {
	mu     sync.RWMutex
	byKey  map[firstOutputKey]*list.Element
	recent list.List
	now    func() time.Time // set before use by tests
}

func (h *firstOutputHistory) timeNow() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// ObserveFirstOutput records a single valid observation for the actual account
// and model. The caller owns the eligibility and timing of the observation.
func (r *Router) ObserveFirstOutput(uid, model string, duration time.Duration) {
	if uid == "" || model == "" || duration <= 0 {
		return
	}
	h := &r.firstOutput
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.timeNow()
	cutoff := now.Add(-firstOutputWindow)
	for oldest := h.recent.Back(); oldest != nil && oldest.Value.(*firstOutputSeries).last.Before(cutoff); oldest = h.recent.Back() {
		h.remove(oldest)
	}
	key := firstOutputKey{uid: uid, model: model}
	el := h.byKey[key]
	if el == nil {
		limit := r.cfg.MaxEntries
		if limit <= 0 || limit > firstOutputMaxKeys {
			limit = firstOutputMaxKeys
		}
		if len(h.byKey) >= limit {
			h.remove(h.recent.Back())
		}
		if h.byKey == nil {
			h.byKey = make(map[firstOutputKey]*list.Element)
		}
		el = h.recent.PushFront(&firstOutputSeries{key: key})
		h.byKey[key] = el
	} else {
		h.recent.MoveToFront(el)
	}
	series := el.Value.(*firstOutputSeries)
	series.last = now
	series.samples[series.next] = firstOutputSample{at: now, duration: duration}
	series.next = (series.next + 1) % len(series.samples)
	series.count = min(series.count+1, len(series.samples))
}

func (h *firstOutputHistory) remove(el *list.Element) {
	delete(h.byKey, el.Value.(*firstOutputSeries).key)
	h.recent.Remove(el)
}

func (h *firstOutputHistory) estimate(key firstOutputKey, cutoff time.Time) (time.Duration, int) {
	el := h.byKey[key]
	if el == nil {
		return 0, 0
	}
	series := el.Value.(*firstOutputSeries)
	if series.last.Before(cutoff) {
		return 0, 0
	}
	// Recompute over retained, unexpired observations only. Starting with a
	// fresh baseline prevents older observations from leaking into the rank.
	var mean time.Duration
	count := 0
	index := (series.next - series.count + len(series.samples)) % len(series.samples)
	for i := 0; i < series.count; i++ {
		sample := series.samples[(index+i)%len(series.samples)]
		if sample.at.Before(cutoff) {
			continue
		}
		if count == 0 {
			mean = sample.duration
		} else {
			mean += (sample.duration - mean) / 5
		}
		count++
	}
	return mean, count
}

// ShadowFirstOutput compares the chosen account with the already scoped plans
// in the same routing snapshot. Both sides must be directly available with
// equal in-flight requests, comparable cache and enough fresh model history.
// The result describes the winner, including the chosen account if it remains
// fastest. An empty UID means there was no valid comparison.
func (r *Router) ShadowFirstOutput(model, chosen string, plans []Plan, states []pool.RoutingState) (uid string, expectedMS int64, samples int) {
	if model == "" || chosen == "" || len(plans) < 2 || len(states) < 2 {
		return "", 0, 0
	}
	var base Plan
	for _, plan := range plans {
		if plan.UID == chosen {
			base = plan
			break
		}
	}
	baseLoad, ready := r.firstOutputDirectLoad(base, states)
	if !ready {
		return "", 0, 0
	}

	h := &r.firstOutput
	h.mu.RLock()
	defer h.mu.RUnlock()
	cutoff := h.timeNow().Add(-firstOutputWindow)
	best, samples := h.estimate(firstOutputKey{uid: chosen, model: model}, cutoff)
	if samples < firstOutputMinSamples {
		return "", 0, 0
	}
	cacheLoss := min(r.cfg.MaxCacheLoss, firstOutputMaxCacheLoss)
	for _, plan := range plans {
		if plan.UID == chosen || plan.InputTokens != base.InputTokens {
			continue
		}
		maxCache := max(base.CacheTokens, plan.CacheTokens)
		minCache := min(base.CacheTokens, plan.CacheTokens)
		if float64(minCache) < float64(maxCache)*(1-cacheLoss) {
			continue
		}
		load, ready := r.firstOutputDirectLoad(plan, states)
		if !ready || load != baseLoad {
			continue
		}
		mean, count := h.estimate(firstOutputKey{uid: plan.UID, model: model}, cutoff)
		if count < firstOutputMinSamples {
			continue
		}
		if uid == "" {
			uid = chosen
		}
		if mean < best || (mean == best && uid != chosen && plan.UID < uid) {
			best, uid, samples = mean, plan.UID, count
		}
	}
	if uid == "" {
		return "", 0, 0
	}
	return uid, best.Milliseconds(), samples
}

type directTier struct {
	inFlight int
	weight   float64
}

func (r *Router) firstOutputDirectLoad(plan Plan, states []pool.RoutingState) (directTier, bool) {
	if plan.UID == "" || plan.QueueSeconds != 0 || plan.CacheTokens < 0 || plan.CacheTokens > plan.InputTokens {
		return directTier{}, false
	}
	for _, state := range states {
		if state.UID != plan.UID {
			continue
		}
		if !state.Healthy || state.Unattached || state.Waiting != 0 || state.InFlight < 0 || state.Limit > 0 && state.InFlight >= state.Limit {
			return directTier{}, false
		}
		// A related request can use a reserved slot. Without a cache match
		// the snapshot cannot establish that this request owns a hot lease.
		if !r.cfg.Shadow && !r.cfg.ProtectionDisabled && plan.CacheTokens < 512 && state.HotSessions > 0 && state.Limit > 1 {
			reserved := min(r.cfg.ReservedSlots, state.Limit-1)
			if state.InFlight >= state.Limit-reserved {
				return directTier{}, false
			}
		}
		return directTier{state.InFlight, state.Weight}, true
	}
	return directTier{}, false
}

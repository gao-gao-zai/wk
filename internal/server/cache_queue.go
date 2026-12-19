package server

import (
	"time"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/pool"
)

// Keep a short opportunity to reuse a sticky slot. Prefer a comparable
// prefix first. A cold move must also pay for the estimated lost prefill;
// if that would consume the remaining budget, retain the normal timeout.
// This is a scheduling hint, not a new queue timeout or an upstream retry.
func queueAlternatives(start time.Time, remaining time.Duration, target cacheroute.Plan, plans []cacheroute.Plan, cfg cacheroute.Config, states []pool.RoutingState, tried map[string]bool) pool.QueueAlternatives {
	const grace = 120 * time.Millisecond
	var q pool.QueueAlternatives
	if target.CacheTokens > noSwitchAbove || remaining <= grace {
		return q
	}
	for _, other := range plans {
		if other.UID != target.UID {
			q.Comparable = append(q.Comparable, pool.QueueCandidate{UID: other.UID, Related: other.CacheTokens >= 512})
			q.ComparableAt = start.Add(grace)
		}
	}
	// Avoid extra timed authority reads on a single-account scope. States
	// are already scoped; health, permissions and capacity are checked again
	// under the pool lock before taking any slot.
	for _, state := range states {
		if state.UID == target.UID || !state.Healthy || tried[state.UID] {
			continue
		}
		penalty := float64(target.CacheTokens) / cfg.InitialPrefillTPS
		if penalty < (remaining - grace).Seconds() {
			q.ColdAt = start.Add(grace + time.Duration(penalty*float64(time.Second)))
		}
		break
	}
	return q
}

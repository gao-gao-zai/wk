package pool

import (
	"math/rand/v2"
	"time"
)

type firstRouteTier struct {
	load   int64
	oldest string
	uids   []string
}

// Keep only the least-loaded candidates in each reservation tier. Their
// existing LRU order decides both the default pick and who can yield once.
func (p *Pool) addFirstRouteCandidateLocked(tier *firstRouteTier, uid string, e *entry) {
	load := e.inFlight.Load()
	if tier.oldest == "" || load < tier.load {
		tier.load = load
		tier.oldest = uid
		tier.uids = tier.uids[:0]
	}
	if load != tier.load {
		return
	}
	last := p.byUID[tier.oldest].lastUsed
	if e.lastUsed.Before(last) || (e.lastUsed.Equal(last) && uid < tier.oldest) {
		tier.oldest = uid
	}
	tier.uids = append(tier.uids, uid)
}

func firstRouteBalanceWeight(e *entry, now time.Time) int64 {
	if e.creditUpdatedAt.IsZero() || now.Sub(e.creditUpdatedAt) > 30*time.Minute || e.unknownCharges > 0 {
		return 5
	}
	remaining := float64(e.credits) - e.spent
	switch {
	case remaining < 400:
		return 4
	case remaining >= 1500:
		return 6
	default:
		return 5
	}
}

// Return a proposal. Record a deferral only after the binding and lease have
// been acquired in the same critical section.
func (p *Pool) preferFirstRouteBalanceLocked(tier firstRouteTier, now time.Time) (uid, deferredUID string) {
	oldest := tier.oldest
	if len(tier.uids) < 2 || p.byUID[oldest].firstAdmissionDeferred {
		return oldest, ""
	}
	weight := firstRouteBalanceWeight(p.byUID[oldest], now)
	alternatives := tier.uids[:0]
	better := false
	for _, candidate := range tier.uids {
		if candidate == oldest || (len(tier.uids) > 2 && candidate == p.lastFirstAdmissionUID) {
			continue
		}
		alternatives = append(alternatives, candidate)
		better = better || firstRouteBalanceWeight(p.byUID[candidate], now) > weight
	}
	if !better {
		return oldest, ""
	}
	draw := p.randInt64N
	if draw == nil {
		draw = rand.Int64N
	}
	alternative := alternatives[draw(int64(len(alternatives)))]
	otherWeight := firstRouteBalanceWeight(p.byUID[alternative], now)
	if otherWeight > weight && draw(otherWeight) < otherWeight-weight {
		return alternative, oldest
	}
	return oldest, ""
}

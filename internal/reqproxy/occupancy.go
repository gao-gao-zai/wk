package reqproxy

import (
	"strings"

	"workbuddy2api/internal/provider"
)

// BindingProvider interprets the existing proxy binding keys, without changing
// the keys used for affinity, group membership or per-account traffic windows.
func BindingProvider(uid string) string {
	switch {
	case strings.HasPrefix(uid, provider.Raccoon+"/"):
		return provider.Raccoon
	case strings.HasPrefix(uid, "ca_"), uid == "codearts-login", strings.HasPrefix(uid, "codearts-login-"):
		return provider.CodeArts
	default:
		return provider.WorkBuddy
	}
}

type occupancyKey struct {
	slot, provider string
}

// slotOccupancy is a transaction-local view. Never cache it across pool locks:
// another relay can change either the bindings or the rule between transactions.
type slotOccupancy struct {
	separate bool
	limit    int
	counts   map[occupancyKey]int
}

func (p *Pool) occupancyLocked() slotOccupancy {
	r := &p.store.st.Rules
	o := slotOccupancy{separate: r.SeparateProviderCounts, limit: r.AccountsPerNode, counts: make(map[occupancyKey]int)}
	for uid, b := range p.bindngs {
		o.counts[o.key(b.SlotID, uid)]++
	}
	return o
}

func (o slotOccupancy) key(slot, uid string) occupancyKey {
	k := occupancyKey{slot: slot}
	if o.separate {
		k.provider = BindingProvider(uid)
	}
	return k
}

func (o slotOccupancy) count(slot, uid string) int {
	return o.counts[o.key(slot, uid)]
}

// pending contains earlier matches in the same provider's import batch.
func (o slotOccupancy) available(slot, uid string, pending int) bool {
	return o.limit <= 0 || pending < o.limit-o.count(slot, uid)
}

func (o slotOccupancy) move(uid, from, to string) {
	o.counts[o.key(from, uid)]--
	o.counts[o.key(to, uid)]++
}

package reqproxy

import (
	"fmt"
	"testing"
	"time"
)

func TestPromotionRequiresRestoredManualPool(t *testing.T) {
	now := time.Now()
	st := DefaultState()
	st.Enabled = true
	nodes := map[string]*Node{}
	for i := 0; i < 230; i++ {
		id := fmt.Sprint(i)
		st.ManualNodes = append(st.ManualNodes, ManualNode{ID: id})
		nodes[id] = &Node{NodeSpec: NodeSpec{ID: id, Source: "manual"}, Probed: true}
		if i < 103 {
			st.Slots = append(st.Slots, Slot{ID: id, NodeID: id})
			st.Bindings[id] = Binding{SlotID: id}
			st.Health[id] = &NodeHealth{CheckedAt: now.Add(-time.Minute)}
		}
	}
	check := func(want bool) {
		t.Helper()
		if reusableManualPool(st, nodes, now, 15*time.Minute) != want {
			t.Fatal("unexpected manual pool state")
		}
	}
	check(true)
	st.Subscriptions = []Subscription{{ID: "new"}}
	check(false)
	st.Subscriptions = nil
	nodes["0"].Probed = false
	check(false)
	nodes["0"].Probed = true
	st.Health["0"].CheckedAt = now.Add(-time.Hour)
	check(false)
	st.Health["0"].CheckedAt = now
	check(true)
	delete(nodes, "1")
	check(false)
}
func TestWarmPromotionRetainsPeriodicHealth(t *testing.T) {
	h := NewHealth(HealthConfig{Interval: 100 * time.Millisecond}, nil, nil)
	tick := make(chan struct{}, 1)
	h.SetSkipRound(func() bool {
		select {
		case tick <- struct{}{}:
		default:
		}
		return true
	})
	h.start(false)
	defer h.Stop()
	select {
	case <-tick:
		t.Fatal("unexpected immediate probe")
	case <-time.After(20 * time.Millisecond):
	}
	select {
	case <-tick:
	case <-time.After(2 * time.Second):
		t.Fatal("periodic probes disabled")
	}
}

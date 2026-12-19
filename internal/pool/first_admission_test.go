package pool

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFirstRouteOrder(t *testing.T) {
	p := admissionPool("A", "B", "C")
	p.mu.Lock()
	defer p.mu.Unlock()
	r := routeRequest("new")
	now := time.Now()
	a, b, c := p.byUID["A"], p.byUID["B"], p.byUID["C"]
	a.inFlight.Store(2)
	b.inFlight.Store(1)
	p.serviceTimes["A"], p.serviceTimes["B"], p.serviceTimes["C"] = time.Second, 12*time.Second, 30*time.Second
	want := func(uid string) {
		t.Helper()
		if got, _ := p.firstRouteLocked("m", r, nil, now); got != uid {
			t.Fatalf("got %q, want %q", got, uid)
		}
	}
	want("C")
	c.inFlight.Store(1)
	c.lastUsed = now
	want("B")
	p.waiters = map[string][]*slotWaiter{"B": {{route: routeRequest("prior")}}}
	want("C")
	c.policy.Weight = .5
	want("A") // Mixed weights retain the configured ranking.
	c.policy.Weight = 1
	c.inFlight.Store(3)
	want("A")
	a.inFlight.Store(3)
	want("") // B has a physical slot but an earlier waiter owns priority.
}

func TestFirstAdmissionCancelledAtGate(t *testing.T) {
	p := New("")
	s := &sharedPool{firstAdmission: make(chan struct{}, 1)}
	s.firstAdmission <- struct{}{}
	p.shared.Store(s)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a, l, b, err := p.AcquireNewRoute(ctx, "m", routeRequest("new"), nil, nil, "", nil)
	if a != nil || l.ID != "" || b.UID != "" || !errors.Is(err, context.Canceled) || len(s.firstAdmission) != 1 {
		t.Fatal("cancelled request took another writer's place")
	}
}

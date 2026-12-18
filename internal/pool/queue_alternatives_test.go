package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func TestQueueAlternativesRespectAdmission(t *testing.T) {
	for _, kind := range []string{"tried", "scope", "cooldown", "queued", "reserved", "warm", "cold", "primary", "disabled"} {
		t.Run(kind, func(t *testing.T) {
			p := modelTestPool(&auth.Auth{UID: "A"}, &auth.Auth{UID: "B"})
			p.waiters = map[string][]*slotWaiter{}
			p.SetMaxInFlight(2)
			p.ConfigureAdmission(AdmissionConfig{Enabled: true, FairQueue: true, ReservedSlots: 1})
			if !p.Acquire("A") || !p.Acquire("A") {
				t.Fatal("hold")
			}
			r := RouteRequest{Tenant: "t", Session: "s", Prefix: "x", Related: true}
			w := &slotWaiter{route: r, enqueued: time.Now()}
			tried := map[string]bool{}
			allow := map[string]bool{"A": true, "B": true}
			now := time.Now()
			q := QueueAlternatives{ColdAt: now, ComparableAt: now, Comparable: []QueueCandidate{{UID: "B"}}}
			want := ""
			switch kind {
			case "tried":
				tried["B"] = true
			case "scope":
				delete(allow, "B")
			case "cooldown":
				p.CooldownModel("B", "m", time.Minute, "model limit")
			case "queued":
				p.waiters["B"] = []*slotWaiter{{}}
			case "reserved", "warm":
				p.Acquire("B")
				p.routeLeases["B"] = map[string]*routeLease{"x": {success: true, expires: now.Add(time.Hour)}}
				if kind == "warm" {
					q.Comparable[0].Related = true
					want = "B"
				}
			case "cold":
				q.Comparable = nil
				want = "B"
			case "primary":
				p.Release("A")
				want = "A"
			case "disabled":
				q = QueueAlternatives{}
			}
			p.waiters["A"] = []*slotWaiter{w}
			got, actual := p.queuedRouteLocked("A", "m", w, tried, allow, q, now)
			if got != want || (kind == "cold" && actual.Related) || (kind == "warm" && !actual.Related) {
				t.Fatalf("got %q related=%t, want %q", got, actual.Related, want)
			}
		})
	}
}

func TestQueueAlternativesKeepTicketAndBudget(t *testing.T) {
	p := modelTestPool(&auth.Auth{UID: "A"}, &auth.Auth{UID: "B"})
	p.SetMaxInFlight(1)
	p.Acquire("A")
	p.Acquire("B")
	defer p.Release("A")
	defer p.Release("B")
	ctx, cancel := context.WithTimeout(t.Context(), 220*time.Millisecond)
	defer cancel()
	_, _, err := p.WaitForRoute(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil, QueueAlternatives{ColdAt: time.Now().Add(20 * time.Millisecond)})
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() == nil {
		t.Fatalf("saturated queue ended early: %v", err)
	}
	awaitQueue(t, p, 0)
}

func TestQueueAlternativesScopeRevokedBeforeBorrow(t *testing.T) {
	p := modelTestPool(&auth.Auth{UID: "A"}, &auth.Auth{UID: "B"})
	p.SetMaxInFlight(1)
	p.Acquire("A")
	defer p.Release("A")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	calls := 0
	_, _, err := p.WaitForRoute(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil, QueueAlternatives{ColdAt: time.Now().Add(25 * time.Millisecond)}, func() (map[string]bool, error) {
		calls++
		if calls > 1 {
			return nil, ErrRouteScopeRevoked
		}
		return nil, nil
	})
	if !errors.Is(err, ErrRouteScopeRevoked) {
		t.Fatal(err)
	}
	awaitQueue(t, p, 0)
	if !p.Acquire("B") {
		t.Fatal("borrowed after revoke")
	}
	p.Release("B")
}

func TestSharedQueueAlternativeLeaseAndNotification(t *testing.T) {
	p, other, store, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	p.ConfigureAdmission(AdmissionConfig{Enabled: true, FairQueue: true})
	b := &auth.Auth{UID: "B", FilePath: "offline-account-B.json"}
	p.Add(b)
	p.SetCredits("B", 1000)
	if err := other.AttachSharedAuths([]*auth.Auth{b}); err != nil {
		t.Fatal(err)
	}
	held := map[string]Lease{}
	for _, uid := range []string{"A", "B"} {
		a, l, err := p.AcquireShared("m", RouteRequest{}, nil, nil, uid, false)
		if a == nil || err != nil {
			t.Fatal("hold", uid, err)
		}
		held[uid] = l
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	type result struct {
		a   *auth.Auth
		l   Lease
		err error
	}
	done := make(chan result, 1)
	go func() {
		a, l, err := other.waitAcquireShared(ctx, "A", "m", 1, 1, RouteRequest{Tenant: "t", Session: "s", Prefix: "x", Related: true}, nil, nil, sharedWaitStrategy{notices: true, fallback: time.Hour, alternatives: QueueAlternatives{ColdAt: time.Now()}})
		done <- result{a, l, err}
	}()
	awaitQueue(t, p, 1)
	if err := p.ReleaseLease(held["B"]); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.a == nil || got.a.UID != "B" || got.l.UID != "B" || got.l.Owner != "new" || got.l.Fence <= held["B"].Fence {
		t.Fatal("wrong borrowed lease", got.err)
	}
	state, _ := sharedRuntime(t, store)
	actual, ok := state.Leases[got.l.ID]
	if !ok || actual.Route.Related || actual.Route.Session != "s" || len(state.Waiters) != 0 || len(state.Leases) != 2 {
		t.Fatal("ticket or actual route not committed together")
	}
	if a, _, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "B", false); a != nil || err != nil {
		t.Fatal("oversold borrowed account", err)
	}
	if p.ReleaseLease(got.l) == nil {
		t.Fatal("released by wrong instance")
	}
	if err := other.ReleaseLease(got.l); err != nil {
		t.Fatal(err)
	}
	if err := p.ReleaseLease(held["A"]); err != nil {
		t.Fatal(err)
	}
	state, _ = sharedRuntime(t, store)
	if len(state.Waiters) != 0 || len(state.Leases) != 0 {
		t.Fatal("leaked waiter or lease")
	}
}

func TestSharedQueueAlternativeTimerAndDirectAdmission(t *testing.T) {
	p, other, _, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	b := &auth.Auth{UID: "B", FilePath: "offline-account-B.json"}
	p.Add(b)
	p.SetCredits("B", 1000)
	if err := other.AttachSharedAuths([]*auth.Auth{b}); err != nil {
		t.Fatal(err)
	}
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || held.ID == "" {
		t.Fatal("hold", err)
	}
	defer p.ReleaseLease(held)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	// No polling, notification or release can mask a missing eligibility wake.
	at := time.Now().Add(100 * time.Millisecond)
	a, l, err := other.waitAcquireShared(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil, sharedWaitStrategy{fallback: time.Hour, alternatives: QueueAlternatives{ColdAt: at}})
	if err != nil || a == nil || a.UID != "B" || time.Now().Before(at) {
		t.Fatal("eligibility timer", err)
	}
	if err = other.ReleaseLease(l); err != nil {
		t.Fatal(err)
	}
	// Fill the global queue with an unrelated ticket. B has a slot again.
	waitCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, _, err := p.WaitAcquireShared(waitCtx, "A", "m", 1, 1, RouteRequest{}, nil, nil)
		done <- err
	}()
	awaitQueue(t, other, 1)
	a, l, err = other.WaitForRoute(ctx, "B", "m", 1, 1, RouteRequest{}, nil, nil, QueueAlternatives{})
	if err != nil || a == nil || a.UID != "B" {
		t.Fatal("free slot rejected by unrelated queue cap", err)
	}
	if err = other.ReleaseLease(l); err != nil {
		t.Fatal(err)
	}
	stop()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("original ticket lost", err)
	}
	awaitQueue(t, p, 0)
}

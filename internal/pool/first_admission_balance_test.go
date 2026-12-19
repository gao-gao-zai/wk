package pool

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/session"
)

func TestFirstRouteBalanceBusyThenEquallyIdle(t *testing.T) {
	p := admissionPool("A", "B")
	p.SetCredits("A", 1000)
	p.SetCredits("B", 9000)
	p.SetRandomSource(rand.New(rand.NewPCG(17, 21)).Int64N)
	router := session.New(session.Config{MaxEntries: 64})
	if !p.Acquire("B") {
		t.Fatal("cannot occupy high balance account")
	}
	first := routeRequest("busy")
	admitFirstBalanceRoute(t, p, router, first, "A")
	p.Release("B")
	if err := p.ReleaseRouteChecked("A", first); err != nil {
		t.Fatal(err)
	}
	const n = 1200
	high, consecutive := 0, 0
	for i := range n {
		r := routeRequest(fmt.Sprintf("cold-%d", i))
		a, _, binding, err := p.AcquireNewRoute(t.Context(), "m", r, nil, router, "", func([]RoutingState) bool { return false })
		if err != nil || a == nil || binding.UID != a.UID {
			t.Fatalf("claim %d: %v", i, err)
		}
		if a.UID == "B" {
			high++
			consecutive++
			if consecutive > 2 {
				t.Fatal("oldest eligible account yielded more than once")
			}
		} else {
			consecutive = 0
		}
		if err := p.ReleaseRouteChecked(a.UID, r); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("equal load, synthetic balance 9000=%d 1000=%d", high, n-high)
	if high <= n/2 || high > n*2/3 {
		t.Fatal("expected a bounded bias toward B")
	}
}

func TestFirstRouteBalanceWeight(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		credits int64
		spent   float64
		updated time.Time
		unknown int
		want    int64
	}{
		{"known zero", 0, 0, now, 0, 4},
		{"below 400 after spending", 400, .25, now, 0, 4},
		{"400", 400, 0, now, 0, 5},
		{"below 1500 after spending", 1500, .25, now, 0, 5},
		{"1500 at age limit", 1500, 0, now.Add(-30 * time.Minute), 0, 6},
		{"stale", 1500, 0, now.Add(-30*time.Minute - time.Nanosecond), 0, 5},
		{"missing", 0, 0, time.Time{}, 0, 5},
		{"unknown charge", 1500, 0, now, 1, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &entry{credits: tc.credits, spent: tc.spent, creditUpdatedAt: tc.updated, unknownCharges: tc.unknown}
			if got := firstRouteBalanceWeight(e, now); got != tc.want {
				t.Fatalf("weight = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFirstRouteBalanceRetainsEligibilityAndLRU(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *Pool)
		allow   map[string]bool
	}{
		{name: "higher load", prepare: func(_ *testing.T, p *Pool) { p.byUID["B"].inFlight.Store(1) }},
		{name: "full", prepare: func(_ *testing.T, p *Pool) { p.byUID["B"].inFlight.Store(3) }},
		{name: "waiting", prepare: func(_ *testing.T, p *Pool) { p.waiters = map[string][]*slotWaiter{"B": {{}}} }},
		{name: "unauthorized", allow: map[string]bool{"A": true}},
		{name: "model cooldown", prepare: func(_ *testing.T, p *Pool) { p.CooldownModel("B", "m", time.Hour, "test") }},
		{name: "same band", prepare: func(_ *testing.T, p *Pool) { p.SetCredits("B", 399) }},
		{name: "mixed custom weights", prepare: func(_ *testing.T, p *Pool) { p.byUID["B"].policy.Weight = .5 }},
		{name: "soft reservation", prepare: func(t *testing.T, p *Pool) {
			warmRoute(t, p, "B", routeRequest("warm"))
			p.byUID["A"].inFlight.Store(2)
			p.byUID["B"].inFlight.Store(2)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := admissionPool("A", "B")
			p.SetCredits("A", 399)
			p.SetCredits("B", 1500)
			if tc.prepare != nil {
				tc.prepare(t, p)
			}
			p.SetRandomSource(func(int64) int64 { t.Fatal("balance draw should not run"); return 0 })
			p.mu.Lock()
			defer p.mu.Unlock()
			if got, deferred := p.firstRouteLocked("m", routeRequest("new"), tc.allow, time.Now()); got != "A" || deferred != "" {
				t.Fatalf("picked %q, deferred %q", got, deferred)
			}
		})
	}
}

func TestFirstRouteBalanceProbabilityAndPreviousPick(t *testing.T) {
	p := admissionPool("A", "B", "C")
	p.SetCredits("A", 399)
	p.SetCredits("B", 1500)
	p.SetCredits("C", 399)
	p.lastFirstAdmissionUID = "B"
	p.mu.Lock()
	defer p.mu.Unlock()
	r := routeRequest("new")
	p.randInt64N = func(int64) int64 { t.Fatal("previous pick should be excluded"); return 0 }
	if uid, deferred := p.firstRouteLocked("m", r, nil, time.Now()); uid != "A" || deferred != "" {
		t.Fatalf("picked %q, deferred %q", uid, deferred)
	}
	allow := map[string]bool{"A": true, "B": true}
	for _, tc := range []struct {
		roll          int64
		uid, deferred string
	}{{1, "B", "A"}, {2, "A", ""}} {
		p.randInt64N = func(n int64) int64 {
			if n == 1 {
				return 0
			}
			if n != 6 {
				t.Fatalf("unexpected draw range: %d", n)
			}
			return tc.roll
		}
		if uid, deferred := p.firstRouteLocked("m", r, allow, time.Now()); uid != tc.uid || deferred != tc.deferred {
			t.Fatalf("roll %d picked %q, deferred %q", tc.roll, uid, deferred)
		}
	}
}

func admitFirstBalanceRoute(t *testing.T, p *Pool, router *session.Router, r RouteRequest, want string) Lease {
	t.Helper()
	a, l, binding, err := p.AcquireNewRoute(t.Context(), "m", r, nil, router, "", func([]RoutingState) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if want == "" {
		if a != nil || binding.UID != "" || l.ID != "" {
			t.Fatal("unexpected admission")
		}
		return Lease{}
	}
	if a == nil || a.UID != want || binding.UID != want || (p.SharedEnabled() && (l.ID == "" || l.UID != want)) {
		t.Fatalf("session %s bound to %q, want %q", r.Session, binding.UID, want)
	}
	return l
}

func TestFirstRouteBalanceDeferralRequiresNewBinding(t *testing.T) {
	p := admissionPool("A", "B")
	p.SetCredits("A", 399)
	p.SetCredits("B", 1500)
	draws := 0
	p.SetRandomSource(func(int64) int64 { draws++; return 0 })
	router := session.New(session.Config{})
	existing := routeRequest("existing")
	if _, err := router.BindNewRoute(t.Context(), nil, existing.Session, "", "A", func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	admitFirstBalanceRoute(t, p, router, existing, "")
	if draws != 2 || p.byUID["A"].firstAdmissionDeferred || p.lastFirstAdmissionUID != "" {
		t.Fatal("a discarded selection changed the next admission")
	}
	for i, want := range []string{"B", "A", "B", "B", "A"} {
		r := routeRequest(string(rune('a' + i)))
		admitFirstBalanceRoute(t, p, router, r, want)
		if err := p.ReleaseRouteChecked(want, r); err != nil {
			t.Fatal(err)
		}
	}
	if p.byUID["A"].firstAdmissionDeferred {
		t.Fatal("selection did not clear the deferral")
	}
}

func sharedFirstBalancePools(t *testing.T) (*Pool, *Pool, *session.Router, *session.Router, *coordination.Store) {
	t.Helper()
	p1, p2, store, _ := sharedTestPools(t)
	b := &auth.Auth{UID: "B", FilePath: "offline-account-B.json"}
	p1.Add(b)
	if err := p2.AttachSharedAuths([]*auth.Auth{b}); err != nil {
		t.Fatal(err)
	}
	p1.SetCredits("A", 399)
	p1.SetCredits("B", 1500)
	p1.ConfigureAdmission(AdmissionConfig{Enabled: true})
	p1.SetRandomSource(func(int64) int64 { return 0 })
	p2.SetRandomSource(func(int64) int64 { return 0 })
	r1 := session.New(session.Config{Authority: store})
	r2 := session.New(session.Config{Authority: p2.shared.Load().store})
	return p1, p2, r1, r2, store
}

func TestSharedFirstRouteBalanceDeferralAcrossMembers(t *testing.T) {
	p1, p2, r1, r2, store := sharedFirstBalancePools(t)
	first := routeRequest("first")
	l1 := admitFirstBalanceRoute(t, p1, r1, first, "B")
	admitFirstBalanceRoute(t, p2, r2, first, "")
	if err := p1.ReleaseLease(l1); err != nil {
		t.Fatal(err)
	}
	state, _ := sharedRuntime(t, store)
	if !state.Accounts["A"].FirstAdmissionDeferred || state.LastFirstAdmissionUID != "B" {
		t.Fatal("release lost another account's deferral")
	}
	l2 := admitFirstBalanceRoute(t, p2, r2, routeRequest("second"), "A")
	state, _ = sharedRuntime(t, store)
	if state.Accounts["A"].FirstAdmissionDeferred || state.LastFirstAdmissionUID != "A" {
		t.Fatal("the second member did not consume the deferral")
	}
	if err := p2.ReleaseLease(l2); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFirstRouteBalanceRollback(t *testing.T) {
	p1, p2, r1, r2, store := sharedFirstBalancePools(t)
	r := routeRequest("aborted")
	s := p1.shared.Load()
	p1.mu.Lock()
	_, l, _, err := p1.acquireNewLocked(t.Context(), s, [24]byte{1}, "m", r, nil, r1, "", func([]RoutingState) bool { return false })
	if err == nil && l.ID == "" {
		t.Error("test did not stage a lease before rollback")
	}
	if s.tx != nil {
		if rollbackErr := s.tx.Rollback(); rollbackErr != nil {
			t.Error(rollbackErr)
		}
	}
	p1.mu.Unlock()
	if err != nil || p1.SharedError() == nil {
		t.Fatalf("stage returned %v, aborted commit returned %v", err, p1.SharedError())
	}
	state, _ := sharedRuntime(t, store)
	if len(state.Leases) != 0 || state.Accounts["A"].FirstAdmissionDeferred || state.LastFirstAdmissionUID != "" {
		t.Fatal("aborted transaction left a lease or deferral")
	}
	if binding, _, err := r2.LookupRoute(t.Context(), r.Session, ""); err != nil || binding.UID != "" {
		t.Fatalf("aborted transaction left binding %q, lookup error %v", binding.UID, err)
	}
	l = admitFirstBalanceRoute(t, p2, r2, r, "B")
	if err := p2.ReleaseLease(l); err != nil {
		t.Fatal(err)
	}
}

func TestSharedFirstRouteBalanceLegacyRewrite(t *testing.T) {
	p1, p2, r1, r2, store := sharedFirstBalancePools(t)
	r := routeRequest("first")
	l := admitFirstBalanceRoute(t, p1, r1, r, "B")
	// An older binary re-encodes the runtime using its known fields.
	err := store.Update(t.Context(), "pool/runtime", func(raw json.RawMessage) (json.RawMessage, error) {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		var accounts map[string]map[string]json.RawMessage
		if err := json.Unmarshal(row["Accounts"], &accounts); err != nil {
			return nil, err
		}
		for _, a := range accounts {
			delete(a, "FirstAdmissionDeferred")
		}
		delete(row, "LastFirstAdmissionUID")
		encoded, err := json.Marshal(accounts)
		if err != nil {
			return nil, err
		}
		row["Accounts"] = encoded
		return json.Marshal(row)
	})
	if err != nil {
		t.Fatal(err)
	}
	state, _ := sharedRuntime(t, store)
	if state.Leases[l.ID].Lease != l || state.LastFirstAdmissionUID != "" || state.Accounts["A"].FirstAdmissionDeferred {
		t.Fatal("legacy rewrite must drop only the new selection hints")
	}
	admitFirstBalanceRoute(t, p2, r2, r, "")
	if err := p1.ReleaseLease(l); err != nil {
		t.Fatal(err)
	}
	// Neither member should reuse its process-local hint after the old write.
	l = admitFirstBalanceRoute(t, p1, r1, routeRequest("next"), "B")
	if err := p1.ReleaseLease(l); err != nil {
		t.Fatal(err)
	}
}

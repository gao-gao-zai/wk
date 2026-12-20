package pool

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"workbuddy2api/internal/coordination"
)

func sharedRevisionReader(t *testing.T, store *coordination.Store) func() int64 {
	t.Helper()
	db, err := sql.Open("pgx", os.Getenv("WB2API_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return func() int64 {
		t.Helper()
		var revision int64
		if err := db.QueryRowContext(t.Context(), `SELECT revision FROM wb2api_coordination_state WHERE domain=$1 AND key='pool/runtime'`, store.Domain()).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
}

func sharedRuntime(t *testing.T, store *coordination.Store) (sharedState, int) {
	t.Helper()
	raw, err := store.View(t.Context(), "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	var state sharedState
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state, len(raw)
}

func updateSharedRuntime(t *testing.T, store *coordination.Store, fn func(*sharedState)) {
	t.Helper()
	if err := store.Update(t.Context(), "pool/runtime", func(raw json.RawMessage) (json.RawMessage, error) {
		var state sharedState
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, err
		}
		fn(&state)
		return json.Marshal(state)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSharedPoolUnchangedTransactionsKeepRevision(t *testing.T) {
	p1, p2, store, _ := sharedTestPools(t)
	revision := sharedRevisionReader(t, store)
	// JSONB reorders keys and adds whitespace. A restored pool also normalizes
	// nil collections; neither representation difference is a state mutation.
	updateSharedRuntime(t, store, func(state *sharedState) {
		state.Routes = nil
		state.ServiceTimes = nil
		state.Waiters = nil
		state.Turns = nil
	})
	before := revision()
	third := New("")
	if err := third.EnableShared(t.Context(), store, "third", func(string) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != before {
		t.Fatalf("joining existing authority rewrote runtime: %d -> %d", before, got)
	}
	for i := 0; i < 4; i++ {
		for _, p := range []*Pool{p1, p2} {
			p.List()
			p.Status("A")
			p.HealthyUIDsForModel("m")
			p.RoutingStates("m", nil)
			p.RouteActivity("A")
			p.RecommendRoute("m", RouteRequest{}, nil, nil)
			p.EffectiveCredits("A")
			if err := p.FlushWithError(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := revision(); got != before {
		t.Fatalf("unchanged reads/flushes rewrote runtime: %d -> %d", before, got)
	}
	p1.SpendCredits("A", 13)
	if got := revision(); got != before+1 {
		t.Fatalf("credit mutation was not committed once: %d -> %d", before, got)
	}
	if credits, _ := p2.EffectiveCredits("A"); credits != 987 {
		t.Fatalf("other instance did not observe credit mutation: %d", credits)
	}
	a, lease, err := p2.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || a == nil {
		t.Fatalf("acquire: %v", err)
	}
	if got := revision(); got != before+2 {
		t.Fatalf("reservation was not committed once: %d -> %d", before, got)
	}
	if state, _ := p1.Status("A"); state.InFlight != 1 {
		t.Fatal("other instance did not observe reservation")
	}
	if err = p2.ReleaseLease(lease); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != before+3 {
		t.Fatalf("release was not committed once: %d -> %d", before, got)
	}
	if err = p2.ReleaseLease(lease); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != before+3 {
		t.Fatal("duplicate release rewrote unchanged runtime")
	}
}

func TestSharedPoolReclaimsIdleRoutesBelowLimit(t *testing.T) {
	p1, p2, store, _ := sharedTestPools(t)
	p1.ConfigureAdmission(AdmissionConfig{Enabled: true, MaxSessions: 4096})
	revision := sharedRevisionReader(t, store)
	active := RouteRequest{Tenant: "t", Session: "active", Prefix: "p"}
	grace := RouteRequest{Tenant: "t", Session: "grace", Prefix: "p"}
	held := Lease{ID: "running", UID: "A", Owner: "old", Fence: 1}
	updateSharedRuntime(t, store, func(state *sharedState) {
		routes := map[string]sharedRoute{}
		for i := 0; i < 2000; i++ {
			r := RouteRequest{Tenant: "t", Session: fmt.Sprintf("expired-%04d", i), Prefix: "p"}
			routes[routeLeaseKey(r)] = sharedRoute{Tenant: r.Tenant, Prefix: r.Prefix, Success: true, Expires: time.Now().Add(-time.Minute)}
		}
		routes[routeLeaseKey(RouteRequest{Session: "zero-expiry"})] = sharedRoute{}
		routes[routeLeaseKey(active)] = sharedRoute{Tenant: "t", Prefix: "p", Active: 1, Success: true, Expires: time.Now().Add(-time.Hour)}
		routes[routeLeaseKey(grace)] = sharedRoute{Tenant: "t", Prefix: "p", Success: true, Expires: time.Now().Add(time.Hour)}
		state.Routes = map[string]map[string]sharedRoute{"A": routes, "empty": {}}
		state.Leases[held.ID] = sharedLease{Lease: held, Route: active, Routed: true}
		state.NextFence = held.Fence
	})
	_, bytesBefore := sharedRuntime(t, store)
	before := revision()
	p1.RoutingStates("m", nil) // Ordinary traffic must reclaim below MaxSessions.
	state, bytesAfter := sharedRuntime(t, store)
	if got := revision(); got != before+1 {
		t.Fatalf("cleanup was not committed once: %d -> %d", before, got)
	}
	if len(state.Routes) != 1 || len(state.Routes["A"]) != 2 || len(state.Leases) != 1 {
		t.Fatal("cleanup retained expired idle routes or lost protected routes")
	}
	if state.Routes["A"][routeLeaseKey(active)].Active != 1 || !state.Routes["A"][routeLeaseKey(grace)].Success {
		t.Fatal("cleanup changed running/grace route semantics")
	}
	if p1.leaseCount != 2 || bytesAfter >= bytesBefore/10 {
		t.Fatalf("cleanup did not shrink tracking: count=%d JSON bytes=%d -> %d", p1.leaseCount, bytesBefore, bytesAfter)
	}
	p2.RoutingStates("m", nil)
	if p2.leaseCount != 2 || revision() != before+1 {
		t.Fatal("other instance revived routes or rewrote clean state")
	}
	if err := p1.ReleaseLease(held); err != nil {
		t.Fatal(err)
	}
	state, _ = sharedRuntime(t, store)
	if len(state.Leases) != 0 || len(state.Routes["A"]) != 1 || p1.leaseCount != 1 {
		t.Fatal("expired running route was not reclaimed after its final release")
	}
	if _, ok := state.Routes["A"][routeLeaseKey(grace)]; !ok {
		t.Fatal("release removed another session's grace")
	}
	t.Logf("reclaimed 2001 expired idle routes below capacity: JSON %d -> %d bytes; running/grace routes retained", bytesBefore, bytesAfter)
}

func TestSharedPoolReadPersistsAccountNormalization(t *testing.T) {
	p1, p2, store, _ := sharedTestPools(t)
	revision := sharedRevisionReader(t, store)
	updateSharedRuntime(t, store, func(state *sharedState) {
		a := state.Accounts["A"]
		a.CredentialPath = ""
		a.State.ModelCooldowns = map[string]modelCooldown{
			"expired": {Until: time.Now().Add(-time.Minute)},
			"future":  {Until: time.Now().Add(time.Hour)},
		}
		state.Accounts["A"] = a
	})
	before := revision()
	p1.Status("A")
	state, _ := sharedRuntime(t, store)
	if revision() != before+1 || state.Accounts["A"].CredentialPath != "offline-account-A.json" {
		t.Fatal("restored local credential metadata was mistaken for an unchanged read")
	}
	if cooldowns := state.Accounts["A"].State.ModelCooldowns; len(cooldowns) != 1 || cooldowns["future"].Until.IsZero() {
		t.Fatal("restored model cooldown expiration was not persisted")
	}
	p2.Status("A")
	if revision() != before+1 {
		t.Fatal("persisted credential path caused repeated writeback")
	}
}

func TestSharedPoolReadCommitsDeadOwnerReaping(t *testing.T) {
	p1, p2, store, setAlive := sharedTestPools(t)
	p1.ConfigureAdmission(AdmissionConfig{Enabled: true})
	revision := sharedRevisionReader(t, store)
	route := RouteRequest{Tenant: "t", Session: "dead", Prefix: "p"}
	held := Lease{ID: "dead-owner", UID: "A", Owner: "old", Fence: 1}
	updateSharedRuntime(t, store, func(state *sharedState) {
		state.Routes["A"] = map[string]sharedRoute{routeLeaseKey(route): {Tenant: "t", Prefix: "p", Active: 1, Expires: time.Now().Add(-time.Hour)}}
		state.Leases[held.ID] = sharedLease{Lease: held, Route: route, Routed: true}
		a := state.Accounts["A"]
		a.Recovering, a.RecoveryOwner, a.RecoveryID = true, "old", 7
		state.Accounts["A"] = a
		state.Waiters["A"] = []sharedWaiter{{ID: "dead", Owner: "old"}, {ID: "live", Owner: "new"}}
		state.Waiters["empty"] = nil
		state.Turns["A"] = sharedTurn{Tenant: "live", Sessions: map[string]string{"live": "s"}}
		state.Turns["empty"] = sharedTurn{}
	})
	setAlive("old", false)
	before := revision()
	p2.Status("A")
	state, _ := sharedRuntime(t, store)
	a := state.Accounts["A"]
	if revision() != before+1 || len(state.Leases) != 0 || len(state.Routes) != 0 || a.Recovering || a.RecoveryOwner != "" || a.RecoveryID != 8 {
		t.Fatal("read did not commit dead lease/recovery/expired-route reaping")
	}
	if len(state.Waiters) != 1 || len(state.Waiters["A"]) != 1 || state.Waiters["A"][0].Owner != "new" || len(state.Turns) != 1 {
		t.Fatal("reaping lost a live waiter or retained empty queue/turn state")
	}
	p2.Status("A")
	if revision() != before+1 {
		t.Fatal("unchanged live waiter triggered another write")
	}
	setAlive("new", false)
	p1.Status("A")
	state, _ = sharedRuntime(t, store)
	if revision() != before+2 || len(state.Waiters) != 0 || len(state.Turns) != 0 {
		t.Fatal("last dead waiter and turn were not committed")
	}
}

func TestSharedPoolCommitFailureStillFencesAndRestores(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			p1, p2, store, _ := sharedTestPools(t)
			revision := sharedRevisionReader(t, store)
			_, held, err := p1.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
			if err != nil || held.ID == "" {
				t.Fatal("initial reservation", err)
			}
			before := revision()
			p1.mu.Lock()
			s := p1.shared.Load()
			if changed {
				p1.byUID["A"].credits = 1
				p1.byUID["A"].inFlight.Store(0)
				delete(s.state.Leases, held.ID)
			}
			// Abort the real PG transaction immediately before either CommitCurrent
			// or Commit. Both errors must preserve the existing permanent fence.
			if err = s.tx.Rollback(); err != nil {
				p1.mu.Unlock()
				t.Fatal(err)
			}
			p1.mu.Unlock()
			if p1.SharedError() == nil || p1.byUID["A"].credits != 1000 || p1.byUID["A"].inFlight.Load() != 1 {
				t.Fatal("failed transaction did not fence and restore the deep snapshot")
			}
			if a, _, err := p1.AcquireShared("m", RouteRequest{}, nil, nil, "A", false); a != nil || err == nil {
				t.Fatal("failed commit admitted work")
			}
			p1.SetCredits("A", 999999)
			state, _ := p2.Status("A")
			if state.Credits != 1000 || state.InFlight != 1 || revision() != before {
				t.Fatal("fenced local state overwrote the authority")
			}
		})
	}
}

func TestSharedCreditEvidenceAcrossLegacyWrite(t *testing.T) {
	_, current, store, _ := sharedTestPools(t)
	confirmed := func(want bool) {
		t.Helper()
		ok, err := current.ConfirmedExhaustionContext(t.Context(), "A", "m", nil)
		if err != nil || ok != want {
			t.Fatalf("confirmed=%t want=%t err=%v", ok, want, err)
		}
	}
	legacyWrite := func(change func(*sharedAccount)) {
		t.Helper()
		updateSharedRuntime(t, store, func(s *sharedState) {
			a := s.Accounts["A"]
			a.State.ConfirmedExhaustion = false
			change(&a)
			s.Accounts["A"] = a
		})
	}
	current.ConfirmCreditExhaustion("A")
	legacyWrite(func(*sharedAccount) {})
	confirmed(true)
	legacyWrite(func(a *sharedAccount) { a.State.ChargeRevision++ })
	confirmed(false)
	current.ConfirmCreditExhaustion("A")
	legacyWrite(func(a *sharedAccount) { a.State.Until = a.State.Until.Add(time.Second) })
	confirmed(false)
	current.ConfirmCreditExhaustion("A")
	legacyWrite(func(a *sharedAccount) { a.CredentialGeneration++ })
	confirmed(false)
}

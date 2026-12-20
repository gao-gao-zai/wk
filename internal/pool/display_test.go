package pool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
)

func TestReadDisplayLocalUsesOneSample(t *testing.T) {
	p := modelTestPool(&auth.Auth{UID: "display"})
	p.SetCredits("display", 1000)
	p.SetMaxInFlight(2)
	out, err := p.ReadDisplay(t.Context(), " m ")
	if err != nil || len(out.Accounts) != 1 || out.Accounts[0].Unattached || out.Total != 1 || out.Healthy != 1 || out.Capacity.Model != "m" || out.Capacity.AvailableSlots != 2 || out.SampledAt.IsZero() {
		t.Fatalf("inconsistent local display: %+v %v", out, err)
	}
	sampled := time.Now()
	p.byUID["display"].until = sampled.Add(1500 * time.Millisecond)
	view := p.displayLocked("m", 17, sampled, false)
	if view.Accounts[0].CoolRemaining != 2 || view.Accounts[0].Cooling != true || view.Cooling != 1 || view.Capacity.HealthyAccounts != 0 || view.Revision != 17 || !view.SampledAt.Equal(sampled) {
		t.Fatal("projection fields used different sample times")
	}
}

func TestReadDisplaySharedFlagsUnattachedCredentials(t *testing.T) {
	_, p, _, _ := sharedTestPools(t)
	attached, err := p.ReadDisplay(t.Context(), "")
	if err != nil || len(attached.Accounts) != 1 || attached.Accounts[0].Unattached {
		t.Fatalf("attached shared account unavailable in display: %+v %v", attached, err)
	}
	p.mu.local.Lock()
	p.byUID["A"].a = &auth.Auth{UID: "A"}
	p.mu.local.Unlock()
	unattached, err := p.ReadDisplay(t.Context(), "")
	if err != nil || len(unattached.Accounts) != 1 || !unattached.Accounts[0].Unattached {
		t.Fatalf("missing shared credential reported as attached: %+v %v", unattached, err)
	}
}

func TestReadDisplaySharedDoesNotLockWriteReapOrReplaceAuthority(t *testing.T) {
	p, display, store, _ := sharedTestPools(t)
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil {
		t.Fatal(err)
	}
	display.shared.Load().alive = func(string) (bool, error) {
		t.Error("display performed a liveness probe")
		return false, errors.New("not for display")
	}
	local := display.byUID["A"]
	revision := sharedRevisionReader(t, store)
	before := revision()
	tx, err := store.Begin(t.Context(), "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, err := display.ReadDisplay(ctx, "m")
	if err != nil || out.Revision != before || out.Total != 1 || len(out.Accounts) != 1 || out.Accounts[0].InFlight != 1 || out.Capacity.InFlight != 1 || out.Capacity.AvailableSlots != 1 {
		t.Fatalf("display blocked on a writer or mixed samples: %+v %v", out, err)
	}
	if display.byUID["A"] != local || display.SharedError() != nil || revision() != before {
		t.Fatal("display changed or fenced the authoritative pool")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := p.ReleaseLease(held); err != nil {
		t.Fatal(err)
	}
}

func TestReadDisplaySharedRuntimeAndV1CompanionAreOneSnapshot(t *testing.T) {
	_, p, store, _ := sharedTestPools(t)
	write := func(value int64) error {
		tx, err := store.Begin(t.Context(), "pool/runtime")
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var state sharedState
		if err = json.Unmarshal(tx.Value(), &state); err != nil {
			return err
		}
		a := state.Accounts["A"]
		a.State.Credits, a.State.UnknownCharges, a.State.ChargeRevision = value, 0, 0 // old V1 main-row shape
		state.Accounts["A"] = a
		data, err := json.Marshal(observations{"A": {Path: a.CredentialPath, Revision: uint64(value), Unknown: int(value)}})
		if err == nil {
			err = tx.WriteRelated(observationKey, data)
		}
		if err != nil {
			return err
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return tx.Commit(raw)
	}
	if err := write(1); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	writeErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for value := int64(2); value <= 32; value++ {
			if err := write(value); err != nil {
				writeErr <- err
				return
			}
		}
	}()
	for i := 0; i < 64; i++ {
		out, err := p.ReadDisplay(t.Context(), "m")
		if err != nil || len(out.Accounts) != 1 || int(out.Accounts[0].Credits) != out.Accounts[0].UnknownCharges {
			wg.Wait()
			t.Fatalf("runtime and V1 companion crossed revisions: %+v %v", out, err)
		}
	}
	wg.Wait()
	select {
	case err := <-writeErr:
		t.Fatal(err)
	default:
	}
}

func TestReadDisplayRejectsFailureWithoutAuthorityFence(t *testing.T) {
	for _, failure := range []string{"missing", "bad-runtime", "bad-companion", "canceled", "closed"} {
		t.Run(failure, func(t *testing.T) {
			_, p, store, _ := sharedTestPools(t)
			ctx := t.Context()
			switch failure {
			case "missing":
				// A read of an uninitialized domain must not bootstrap an empty pool.
				p.shared.Load().store = newEmptyDisplayStore(t, store.Domain()+"/missing")
			case "bad-runtime":
				if err := store.Update(ctx, "pool/runtime", func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"Version":99}`), nil }); err != nil {
					t.Fatal(err)
				}
			case "bad-companion":
				tx, err := store.Begin(ctx, "pool/runtime")
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.WriteRelated(observationKey, json.RawMessage(`null`)); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				if err := tx.CommitCurrent(); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "closed":
				if err := p.shared.Load().store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := p.ReadDisplay(ctx, "m"); err == nil || len(out.Accounts) != 0 || out.Total != 0 || !out.SampledAt.IsZero() {
				t.Fatal("display returned stale or partial success on a failed read")
			}
			if p.SharedError() != nil {
				t.Fatal("pure display failure fenced authoritative operations")
			}
		})
	}
}

func TestReadDisplayRejectsExpiredProjection(t *testing.T) {
	_, p, _, _ := sharedTestPools(t)
	p.mu.local.Lock()
	result := make(chan error, 1)
	go func() { _, err := p.ReadDisplay(t.Context(), "m"); result <- err }()
	// An authority writer may retain the local mutex. Display must time out
	// without waiting for that writer to finish or returning an old projection.
	select {
	case err := <-result:
		p.mu.local.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired display projection was accepted: %v", err)
		}
	case <-time.After(5 * time.Second):
		p.mu.local.Unlock()
		t.Fatal("expired display projection did not finish")
	}
}

func newEmptyDisplayStore(t *testing.T, domain string) *coordination.Store {
	t.Helper()
	store, err := coordination.OpenPostgres(t.Context(), os.Getenv("WB2API_TEST_POSTGRES_DSN"), domain)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

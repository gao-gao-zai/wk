package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
)

func requireRouteDeadline(t *testing.T, call func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- call(ctx) }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked routing returned %v, want deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("routing did not return while the lock was held")
	}
}

func TestPinnedLocalAdmissionSharesQueueWithOrdinaryReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m poolMutex
		m.local.Lock()
		order := make(chan int, 4)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i := range 4 {
			go func() {
				if i == 0 || i == 2 {
					wait := t.Context()
					if i == 0 {
						wait = ctx
					}
					if err := m.lockLocalContext(wait); err != nil {
						if i != 0 || !errors.Is(err, context.Canceled) {
							t.Error(err)
						}
						order <- -1
						return
					}
				} else {
					m.local.Lock()
				}
				order <- i
				m.local.Unlock()
			}()
			synctest.Wait()
		}
		cancel()
		synctest.Wait()
		m.local.Unlock()
		for _, want := range []int{-1, 1, 2, 3} {
			if got := <-order; got != want {
				t.Fatalf("lock order %d, want %d", got, want)
			}
		}
	})
}

func TestPinnedLocalAdmissionHonorsLockDeadline(t *testing.T) {
	acct := &auth.Auth{UID: "A"}
	p := modelTestPool(acct)
	route := RouteRequest{NoAlternatives: true}
	tests := map[string]func(context.Context) error{
		"pick": func(ctx context.Context) error {
			_, err := p.PickAndAcquireByUIDForRouteContext(ctx, "A", "m", route, nil, nil)
			return err
		},
		"queue": func(ctx context.Context) error {
			_, _, err := p.WaitForRoute(ctx, "A", "m", 1, 2, route, nil, nil, QueueAlternatives{})
			return err
		},
		"dispatch": func(ctx context.Context) error {
			_, err := p.DispatchAllowedContext(ctx, acct, "m")
			return err
		},
		"states": func(ctx context.Context) error {
			_, err := p.RoutingStatesContext(ctx, "m", nil)
			return err
		},
		"region and selection": func(ctx context.Context) error {
			_, err := p.RoutingAccounts(ctx, map[string]bool{"A": true})
			return err
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			p.mu.local.Lock()
			defer p.mu.local.Unlock()
			requireRouteDeadline(t, call)
			if p.totalWaiters != 0 || p.byUID["A"].inFlight.Load() != 0 {
				t.Fatal("canceled request acquired capacity")
			}
		})
	}
	a, err := p.PickAndAcquireByUIDForRouteContext(t.Context(), "A", "m", route, nil, nil)
	if a != acct || err != nil {
		t.Fatalf("pool could not admit the next request: %v", err)
	}
	if err := p.ReleaseRouteChecked(acct.UID, route); err != nil {
		t.Fatal(err)
	}
}

func TestPinnedSharedAdmissionHonorsRowDeadline(t *testing.T) {
	p, other, store, _ := sharedTestPools(t)
	route := RouteRequest{NoAlternatives: true}
	a := p.byUID["A"].a
	if _, err := store.Changes(t.Context()); err != nil {
		t.Fatal(err)
	}
	tx, err := store.Begin(t.Context(), "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tests := map[string]func(context.Context) error{
		"pick": func(ctx context.Context) error {
			_, _, err := p.AcquireSharedContext(ctx, "m", route, nil, nil, "A", true)
			return err
		},
		"queue": func(ctx context.Context) error {
			_, _, err := p.WaitForRoute(ctx, "A", "m", 1, 2, route, nil, nil, QueueAlternatives{})
			return err
		},
		"dispatch": func(ctx context.Context) error {
			_, err := p.DispatchAllowedContext(ctx, a, "m")
			return err
		},
		"states": func(ctx context.Context) error {
			_, err := p.RoutingStatesContext(ctx, "m", nil)
			return err
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) { requireRouteDeadline(t, call) })
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	_, lease, err := p.AcquireSharedContext(t.Context(), "m", route, nil, nil, "A", true)
	if err != nil || lease.ID == "" {
		t.Fatalf("canceled row acquisition fenced the pool: %v", err)
	}
	if err := p.ReleaseLease(lease); err != nil {
		t.Fatal(err)
	}
	state, _ := sharedRuntime(t, store)
	if len(state.Leases) != 0 || len(state.Waiters) != 0 || p.SharedError() != nil || other.SharedError() != nil {
		t.Fatal("row cancellation left authority fenced or a reservation active")
	}
}

func TestPinnedSharedDirectCancellationDuringCommitReleasesLease(t *testing.T) {
	p, _, store, _ := sharedTestPools(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.shared.Load().observe = func(phase string, _ time.Duration, _ int) {
		if phase == "encode" {
			cancel()
		}
	}
	a, lease, err := p.AcquireSharedContext(ctx, "m", RouteRequest{NoAlternatives: true}, nil, nil, "A", true)
	var receipt *accountpolicy.LeaseAdmissionError
	if a != nil || lease.ID != "" || !errors.Is(err, context.Canceled) || !errors.As(err, &receipt) || !receipt.ReleaseConfirmed {
		t.Fatalf("missing canceled admission release receipt: %v", err)
	}
	state, _ := sharedRuntime(t, store)
	if len(state.Leases) != 0 || len(state.Waiters) != 0 || p.SharedError() != nil {
		t.Fatal("caller cancellation affected commit or left a lease")
	}
}

func TestPinnedSharedCancellationRemovesRegisteredTicket(t *testing.T) {
	p, holder, store, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	route := RouteRequest{Tenant: "test", Session: "pinned", NoAlternatives: true}
	_, held, err := holder.AcquireShared("m", route, nil, nil, "A", true)
	if err != nil || held.ID == "" {
		t.Fatalf("occupy the only slot: %v", err)
	}
	defer holder.ReleaseLease(held)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := p.WaitForRoute(ctx, "A", "m", 1, 2, route, nil, nil, QueueAlternatives{})
		result <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		state, _ := sharedRuntime(t, store)
		if len(state.Waiters["A"]) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not register a queue ticket")
		}
		time.Sleep(time.Millisecond)
	}
	tx, err := store.Begin(t.Context(), "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	cancel()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queue cleanup remained blocked after the row lock was released")
	}
	state, _ := sharedRuntime(t, store)
	if len(state.Waiters) != 0 || len(state.Leases) != 1 || p.SharedError() != nil {
		t.Fatal("canceled waiter changed an unrelated lease or leaked its ticket")
	}
}

func TestPinnedSharedReadCanCancelWithoutAbandoningBatch(t *testing.T) {
	p, _, _, _ := sharedTestPools(t)
	acct := p.byUID["A"].a
	var transactions atomic.Int64
	s := p.shared.Load()
	s.observe = func(phase string, _ time.Duration, _ int) {
		if phase == "begin" {
			transactions.Add(1)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.mu.local.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.local.Unlock()
		}
	}()
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() {
		_, err := p.RoutingStatesContext(ctx, "m", nil)
		first <- err
	}()
	go func() {
		allowed, err := p.DispatchAllowedContext(t.Context(), acct, "m")
		if err == nil && !allowed {
			err = ErrAccountUnavailable
		}
		second <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.reads.mu.Lock()
		batched := s.reads.pending != nil && len(s.reads.pending.queries) == 2
		s.reads.mu.Unlock()
		if batched {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bounded reads did not join the same batch")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expired member returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled reader waited for its batch")
	}
	p.mu.local.Unlock()
	locked = false
	select {
	case err := <-second:
		if err != nil || transactions.Load() != 1 || p.SharedError() != nil {
			t.Fatalf("surviving member returned %v after %d transactions", err, transactions.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("surviving reader never received the snapshot")
	}
}

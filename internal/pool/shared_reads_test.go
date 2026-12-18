package pool

import (
	"sync/atomic"
	"testing"
	"time"
)

// Hold the local mutex to deterministically queue all readers BEFORE the
// authority read. They must see a revocation committed by the other member.
func TestSharedReadBatchSealsBeforeAuthorityRead(t *testing.T) {
	p, other, _, _ := sharedTestPools(t)
	a, l, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || a == nil {
		t.Fatal("reserve", err)
	}
	defer p.ReleaseLease(l)
	s := p.shared.Load()
	var begun atomic.Int64
	s.observe = func(phase string, _ time.Duration, _ int) {
		if phase == "begin" {
			begun.Add(1)
		}
	}
	const n = 24
	result := make(chan bool, n)
	p.mu.local.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.local.Unlock()
		}
	}()
	for i := 0; i < n; i++ {
		go func(i int) {
			switch i % 3 {
			case 0:
				result <- p.DispatchAllowed(a, "m")
			case 1:
				result <- p.HealthyForModel("A", "m")
			default:
				states := p.RoutingStates("m", nil)
				result <- len(states) != 1 || states[0].Healthy
			}
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		q := &s.reads
		q.mu.Lock()
		ready := q.pending != nil && len(q.pending.queries) == n
		q.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("batch never filled")
		}
		time.Sleep(time.Millisecond)
	}
	other.Disable("A", "manual disabled")
	if err := other.SharedError(); err != nil {
		t.Fatal(err)
	}
	p.mu.local.Unlock()
	locked = false
	for i := 0; i < n; i++ {
		if <-result {
			t.Error("reader missed cross-member disable")
		}
	}
	if begun.Load() != 1 || p.SharedError() != nil {
		t.Fatalf("wanted one transaction, got %d (%v)", begun.Load(), p.SharedError())
	}
	other.Enable("A")
	if !p.DispatchAllowed(a, "m") || begun.Load() != 2 {
		t.Fatal("next read reused previous transaction")
	}
}

func TestSharedReadBatchNoLateJoin(t *testing.T) {
	p, _, _, _ := sharedTestPools(t)
	started := make(chan struct{})
	release := make(chan struct{})
	first := make(chan struct{})
	var transactions atomic.Int64
	s := p.shared.Load()
	s.observe = func(phase string, _ time.Duration, _ int) {
		if phase == "begin" {
			transactions.Add(1)
		}
	}
	go func() { p.readCurrent(func() { close(started); <-release }); close(first) }()
	<-started
	second := make(chan bool, 1)
	go func() { second <- p.HealthyForModel("A", "m") }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.reads.mu.Lock()
		ready := s.reads.pending != nil
		s.reads.mu.Unlock()
		if ready || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	<-first
	if !<-second || transactions.Load() != 2 {
		t.Fatal("late reader joined an already sampled transaction")
	}
}

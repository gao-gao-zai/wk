package pool

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Replays only the account-pool part of a successful request with no active
// hold or refresh. No network generation or real credentials are involved.
// The same benchmark can run on the baseline with WB_BENCH_BASELINE=1.
func BenchmarkDispatchPool(b *testing.B) {
	if os.Getenv("WB2API_TEST_POSTGRES_DSN") == "" {
		b.Skip("isolated PostgreSQL required")
	}
	baseline := os.Getenv("WB_BENCH_BASELINE") == "1"
	f := newSharedBaselineFixture(b, 95)
	p := f.pools[0]
	var begins atomic.Int64
	p.shared.Load().observe = func(name string, _ time.Duration, _ int) {
		if name == "begin" {
			begins.Add(1)
		}
	}
	var workers atomic.Int64
	var mu sync.Mutex
	var hist sharedBaselineHistogram
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		uid := fmt.Sprintf("baseline-%04d", workers.Add(1)-1)
		for pb.Next() {
			start := time.Now()
			if baseline {
				p.List()
			}
			p.RoutingStates("m", nil)
			if baseline {
				p.List()
				p.List()
			}
			p.RoutingStates("m", nil)
			a, l, err := p.AcquireShared("m", RouteRequest{}, nil, nil, uid, false)
			if err != nil || a == nil {
				b.Error("acquire failed", err)
				return
			}
			if baseline && !p.DispatchAllowed(a, "m") {
				b.Error("baseline denied")
				return
			}
			if !p.DispatchAllowed(a, "m") || !p.DispatchAllowed(a, "m") {
				b.Error("dispatch denied")
				return
			}
			elapsed := time.Since(start)
			if err := p.ReleaseLease(l); err != nil {
				b.Error("release failed")
				return
			}
			mu.Lock()
			hist.observe(elapsed)
			mu.Unlock()
		}
	})
	b.StopTimer()
	p.shared.Load().observe = nil
	hist.report(b, "pre-send")
	b.ReportMetric(float64(begins.Load())/float64(b.N), "transactions/op")
	f.verify(b)
}

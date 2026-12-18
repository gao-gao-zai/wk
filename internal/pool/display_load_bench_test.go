package pool

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Identical fixture on both revisions: continuous authority work on 95
// synthetic accounts. A failed read is reported separately, never retried.
// Each iteration issues a simultaneous burst of eight display snapshots.
func BenchmarkDisplayUnderLoad(b *testing.B) {
	if os.Getenv("WB2API_TEST_POSTGRES_DSN") == "" {
		b.Skip("isolated PostgreSQL required")
	}
	f := newSharedBaselineFixture(b, 95)
	p := f.pools[0]
	const workers = 8
	var calls, failed atomic.Int64
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(b.Context())
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if len(p.RoutingStates("m", nil)) != 95 || p.SharedError() != nil {
					failed.Add(1)
					return
				}
				calls.Add(1)
			}
		}()
	}
	defer func() { cancel(); wg.Wait() }()
	for calls.Load() < workers {
		if failed.Load() != 0 {
			b.Fatal("authority setup failed")
		}
		time.Sleep(time.Millisecond)
	}
	var hist sharedBaselineHistogram
	type sample struct {
		elapsed time.Duration
		ok      bool
	}
	out := make(chan sample, workers)
	var errors int
	b.ResetTimer()
	for range b.N {
		for range workers {
			go func() {
				start := time.Now()
				display, err := p.ReadDisplay(ctx, "m")
				out <- sample{time.Since(start), err == nil && display.Total == 95 && len(display.Accounts) == 95}
			}()
		}
		for range workers {
			got := <-out
			if !got.ok {
				errors++
			}
			hist.observe(got.elapsed)
		}
	}
	b.StopTimer()
	cancel()
	wg.Wait()
	if failed.Load() != 0 || p.SharedError() != nil {
		b.Fatal("authority failed")
	}
	hist.report(b, "display")
	b.ReportMetric(float64(errors), "errors")
	b.ReportMetric(float64(b.N*workers), "reads")
	b.ReportMetric(float64(calls.Load()), "authority-reads")
	f.verify(b)
}

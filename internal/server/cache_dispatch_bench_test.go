package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
)

// BenchmarkCacheDispatchPressure is an offline, identical-source comparison of
// real session resolution and chatRoute admission. Copy this file unchanged to
// both revisions. No HTTP handler/upstream request is executed. One iteration is
// one burst, not one request; acquire/queue metrics sample each request. For example:
//
//	go test ./internal/server -run '^$' -bench '^BenchmarkCacheDispatchPressure$' -benchtime=20x -count=3
//
// Keep GOMAXPROCS/the machine identical. Setup, holder cleanup and invariant
// checks are outside the benchmark timer. Timed work includes burst scheduling,
// beginResolvedChatRoute, acquire and release. Fixture cache observations are
// deliberately synthetic: they seed actual router records, never replace Plans
// or selection. They remain frozen during each burst (no success/Observe calls).
func BenchmarkCacheDispatchPressure(b *testing.B) {
	for _, width := range []int{1, 16} {
		for _, scenario := range []string{"cold_idle_alternate", "low_cache_idle_alternate", "warm_primary_releases", "cold_full_other_releases"} {
			b.Run(fmt.Sprintf("%s/workers=%d", scenario, width), func(b *testing.B) {
				benchmarkCacheDispatchBurst(b, width, scenario)
			})
		}
	}
}

type cacheDispatchSample struct {
	elapsed, queue time.Duration
	uid            string
	err            error
	predicted      int
	bindingChanged bool
}

func benchmarkCacheDispatchBurst(b *testing.B, width int, scenario string) {
	const model = "deepseek-v4.1-flash"
	const budget = 500 * time.Millisecond
	const releaseAfter = 5 * time.Millisecond
	samples := make([]cacheDispatchSample, 0, b.N*width)
	waveDurations := make([]time.Duration, 0, b.N)
	b.StopTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		p := routingPool()
		p.SetMaxInFlight(width)
		sess := routingSession(p)
		h := NewHandler(Config{Pool: p, Session: sess, CacheRouting: cacheroute.Config{
			WaitTimeout: budget, MaxCacheLoss: .1, MaxPending: width * 2,
			MaxPendingTotal: width * 4, Salt: []byte("offline-dispatch-benchmark"),
		}})
		// The first user message defines the common root. A later large message
		// permits a genuinely low-coverage record without changing that root.
		prefix := map[string]any{"model": model, "messages": []any{
			map[string]any{"role": "user", "content": "fixed-root"},
		}}
		doc := map[string]any{"model": model, "messages": []any{
			map[string]any{"role": "user", "content": "fixed-root"},
			map[string]any{"role": "assistant", "content": strings.Repeat("history ", 4096)},
			map[string]any{"role": "user", "content": "continue"},
		}}
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		if scenario == "low_cache_idle_alternate" {
			h.cacheRouter.Observe("A", h.cacheRouter.Build(routeNamespace(req), model, prefix), 256, 0, 0, true, time.Millisecond, budget)
		}
		if scenario == "warm_primary_releases" {
			h.cacheRouter.Observe("A", h.cacheRouter.Build(routeNamespace(req), model, doc), 10000, 9000, 0, true, time.Millisecond, releaseAfter)
		}
		// Verify seeded cache coverage without constraining which account the
		// implementation must choose in the cold/low-cache comparison.
		if scenario == "low_cache_idle_alternate" || scenario == "warm_primary_releases" {
			trace := h.cacheRouter.Build(routeNamespace(req), model, doc)
			plans := h.cacheRouter.Plans("A", trace, p.RoutingStates(model, nil), nil)
			if len(plans) == 0 || plans[0].UID != "A" {
				b.Fatal("fixture primary cache record missing")
			}
			if scenario == "low_cache_idle_alternate" && (plans[0].CacheTokens <= 0 || plans[0].CacheTokens >= 512) {
				b.Fatalf("fixture is not low cache: %d", plans[0].CacheTokens)
			}
			if scenario == "warm_primary_releases" && plans[0].CacheTokens < 9000 {
				b.Fatalf("fixture is not high cache: %d", plans[0].CacheTokens)
			}
		}
		// Hold every primary slot before resolving any request, and never
		// release A in the alternate/full-other scenarios. This avoids accidentally
		// benchmarking only a briefly busy primary that becomes free mid-run.
		heldA, heldB := width, 0
		for n := 0; n < width; n++ {
			if !p.Acquire("A") {
				b.Fatal("could not fill primary")
			}
		}
		if scenario == "cold_full_other_releases" {
			heldB = width
			for n := 0; n < width; n++ {
				if !p.Acquire("B") {
					b.Fatal("could not fill alternate")
				}
			}
		}
		// Resolve identities/bindings before timing, just as an existing sticky
		// conversation would have them. beginResolvedChatRoute stays timed.
		identities := make([]func(context.Context) cacheDispatchSample, width)
		for worker := 0; worker < width; worker++ {
			identity := h.sessionResolver.Resolve(routeNamespace(req), map[string]any{"conversation_id": fmt.Sprintf("sticky-%d", worker)}, doc, req.Header)
			key := identity.AccountKey(model)
			sess.Bind(key, "A")
			identities[worker] = func(ctx context.Context) cacheDispatchSample {
				start := time.Now()
				route := h.beginResolvedChatRoute(req, identity, model, doc, nil)
				acct, err := route.acquire(ctx, nil, nil)
				sample := cacheDispatchSample{elapsed: time.Since(start), queue: route.wait, err: err, predicted: route.predicted}
				if acct != nil {
					sample.uid = acct.UID
					if releaseErr := route.release(acct.UID); releaseErr != nil {
						sample.err = releaseErr
					}
				}
				lease, ok := sess.LookupLease(key)
				sample.bindingChanged = !ok || lease.UID != "A"
				return sample
			}
		}
		startBurst := make(chan struct{})
		results := make(chan cacheDispatchSample, width)
		ctx, cancel := context.WithTimeout(context.Background(), 3*budget)
		var ready sync.WaitGroup
		ready.Add(width)
		for _, execute := range identities {
			go func(execute func(context.Context) cacheDispatchSample) {
				ready.Done()
				<-startBurst
				results <- execute(ctx)
			}(execute)
		}
		ready.Wait()
		releaseDone := make(chan struct{})
		if scenario == "warm_primary_releases" || scenario == "cold_full_other_releases" {
			uid := "A"
			if scenario == "cold_full_other_releases" {
				uid = "B"
			}
			go func() {
				<-startBurst
				time.Sleep(releaseAfter)
				for n := 0; n < width; n++ {
					p.Release(uid)
				}
				close(releaseDone)
			}()
		} else {
			close(releaseDone)
		}
		b.StartTimer()
		waveStart := time.Now()
		close(startBurst)
		for worker := 0; worker < width; worker++ {
			samples = append(samples, <-results)
		}
		waveDurations = append(waveDurations, time.Since(waveStart))
		b.StopTimer()
		cancel()
		<-releaseDone
		if scenario == "warm_primary_releases" {
			heldA = 0
		}
		if scenario == "cold_full_other_releases" {
			heldB = 0
		}
		for _, state := range p.RoutingStates(model, nil) {
			wantHeld := heldB
			if state.UID == "A" {
				wantHeld = heldA
			}
			if state.InFlight != wantHeld || state.Waiting != 0 {
				b.Fatalf("holder/capacity invariant: uid=%s in_flight=%d want=%d waiting=%d", state.UID, state.InFlight, wantHeld, state.Waiting)
			}
		}
		for n := 0; n < heldA; n++ {
			p.Release("A")
		}
		for n := 0; n < heldB; n++ {
			p.Release("B")
		}
	}
	var successful, failed, primary, alternate, queued, changed, predicted int
	var acquireTimes, queueTimes []time.Duration
	for _, sample := range samples {
		acquireTimes = append(acquireTimes, sample.elapsed)
		queueTimes = append(queueTimes, sample.queue)
		if sample.err != nil || sample.uid == "" {
			failed++
		} else {
			successful++
			if sample.uid == "A" {
				primary++
			} else {
				alternate++
			}
		}
		if sample.queue > 0 {
			queued++
		}
		if sample.bindingChanged {
			changed++
		}
		predicted += sample.predicted
	}
	denom := float64(len(samples))
	b.ReportMetric(float64(successful), "successes")
	b.ReportMetric(float64(failed), "failures")
	b.ReportMetric(float64(primary)/denom*100, "primary-%")
	b.ReportMetric(float64(alternate)/denom*100, "alternate-%")
	b.ReportMetric(float64(queued)/denom*100, "queued-%")
	b.ReportMetric(float64(predicted)/denom, "predicted-tokens/request")
	cacheDispatchReportTimes(b, "acquire", acquireTimes)
	cacheDispatchReportTimes(b, "queue", queueTimes)
	cacheDispatchReportTimes(b, "wave", waveDurations)
	b.Logf("requests=%d success=%d failure=%d primary=%d alternate=%d queued=%d changed_bindings=%d; budget=%s synthetic_release=%s", len(samples), successful, failed, primary, alternate, queued, changed, budget, releaseAfter)
	if changed != 0 {
		b.Errorf("healthy sticky primary was replaced: %d requests", changed)
	}
	// Warm-primary retention is an explicit functional guard, not a timing
	// threshold. Cold/low-cache outcomes are reported without assuming a winner.
	if scenario == "warm_primary_releases" && (primary != len(samples) || failed != 0) {
		b.Errorf("warm primary not retained: primary=%d failure=%d total=%d", primary, failed, len(samples))
	}
}

func cacheDispatchReportTimes(b *testing.B, name string, values []time.Duration) {
	if len(values) == 0 {
		return
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	var sum time.Duration
	for _, value := range values {
		sum += value
	}
	b.ReportMetric(float64(sum)/float64(len(values))/float64(time.Microsecond), name+"-mean-us")
	for _, quantile := range []struct {
		name string
		pct  int
	}{{"p50", 50}, {"p95", 95}, {"p99", 99}, {"max", 100}} {
		index := (len(values)*quantile.pct+99)/100 - 1
		b.ReportMetric(float64(values[index])/float64(time.Microsecond), name+"-"+quantile.name+"-us")
	}
}

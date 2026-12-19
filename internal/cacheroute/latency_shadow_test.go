package cacheroute

import (
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/pool"
)

func observeFirstOutputs(r *Router, uid, model string, n int, d time.Duration) {
	for range n {
		r.ObserveFirstOutput(uid, model, d)
	}
}

func firstOutputCandidates() ([]Plan, []pool.RoutingState) {
	plans := []Plan{
		{UID: "a", InputTokens: 4000, CacheTokens: 2000},
		{UID: "b", InputTokens: 4000, CacheTokens: 1800},
	}
	states := []pool.RoutingState{
		{UID: "a", Healthy: true, InFlight: 1, Limit: 3},
		{UID: "b", Healthy: true, InFlight: 1, Limit: 3},
	}
	return plans, states
}

func TestShadowFirstOutputUsesSameModelFreshEWMA(t *testing.T) {
	r := testRouter(t, Config{MaxCacheLoss: .25})
	plans, states := firstOutputCandidates()
	now := time.Unix(42, 0)
	r.firstOutput.now = func() time.Time { return now }

	observeFirstOutputs(r, "a", "m", 5, 1100*time.Millisecond)
	observeFirstOutputs(r, "b", "m", 4, 900*time.Millisecond)
	observeFirstOutputs(r, "b", "other-model", 5, 50*time.Millisecond)
	r.ObserveFirstOutput("b", "m", 0)
	if uid, ms, n := r.ShadowFirstOutput("m", "a", plans, states); uid != "" || ms != 0 || n != 0 {
		t.Fatalf("returned %q, %d ms, %d samples without enough same-model observations", uid, ms, n)
	}

	r.ObserveFirstOutput("b", "m", 400*time.Millisecond)
	if uid, ms, n := r.ShadowFirstOutput("m", "a", plans, states); uid != "b" || ms != 800 || n != 5 {
		t.Fatalf("got %q, %d ms, %d samples, want b, 800 ms, 5 samples", uid, ms, n)
	}
}

func TestShadowFirstOutputRejectsIncomparableCandidates(t *testing.T) {
	tests := []struct {
		name   string
		modify func([]Plan, []pool.RoutingState)
	}{
		{"excluded from shortlist", func(p []Plan, _ []pool.RoutingState) { p[1].UID = "" }},
		{"excluded from state scope", func(_ []Plan, s []pool.RoutingState) { s[1].UID = "" }},
		{"unattached on this member", func(_ []Plan, s []pool.RoutingState) { s[1].Unattached = true }},
		{"different scheduling weight", func(_ []Plan, s []pool.RoutingState) { s[1].Weight = 2 }},
		{"chosen excluded", func(p []Plan, _ []pool.RoutingState) { p[0].UID = "" }},
		{"unhealthy", func(_ []Plan, s []pool.RoutingState) { s[1].Healthy = false }},
		{"full", func(_ []Plan, s []pool.RoutingState) { s[1].Limit = 1 }},
		{"already queued", func(_ []Plan, s []pool.RoutingState) { s[1].Waiting = 1 }},
		{"chosen queued", func(_ []Plan, s []pool.RoutingState) { s[0].Waiting = 1 }},
		{"plan predicts wait", func(p []Plan, _ []pool.RoutingState) { p[1].QueueSeconds = 1 }},
		{"different load", func(_ []Plan, s []pool.RoutingState) { s[1].InFlight = 0 }},
		{"different input estimate", func(p []Plan, _ []pool.RoutingState) { p[1].InputTokens = 4500 }},
		{"too much cache loss", func(p []Plan, _ []pool.RoutingState) { p[1].CacheTokens = 1799 }},
		{"cold mixed with warm", func(p []Plan, _ []pool.RoutingState) { p[1].CacheTokens = 0 }},
		{"reserved for hot requests", func(p []Plan, s []pool.RoutingState) {
			p[0].CacheTokens, p[1].CacheTokens = 0, 0
			s[0].InFlight, s[1].InFlight = 2, 2
			s[1].HotSessions = 1
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testRouter(t, Config{MaxCacheLoss: .25})
			observeFirstOutputs(r, "a", "m", 5, 2*time.Second)
			observeFirstOutputs(r, "b", "m", 5, time.Second)
			plans, states := firstOutputCandidates()
			tt.modify(plans, states)
			if uid, ms, n := r.ShadowFirstOutput("m", "a", plans, states); uid != "" || ms != 0 || n != 0 {
				t.Fatalf("returned %q, %d ms, %d samples for an invalid comparison", uid, ms, n)
			}
		})
	}
}

func TestShadowFirstOutputAcceptsColdOrRelatedRoutesAndKeepsChosenOnTie(t *testing.T) {
	r := testRouter(t, Config{MaxCacheLoss: .1})
	observeFirstOutputs(r, "a", "m", 5, time.Second)
	observeFirstOutputs(r, "b", "m", 5, time.Second)
	plans, states := firstOutputCandidates()
	states[0].InFlight, states[1].InFlight = 2, 2
	states[0].HotSessions, states[1].HotSessions = 1, 1
	if uid, ms, n := r.ShadowFirstOutput("m", "b", plans, states); uid != "b" || ms != 1000 || n != 5 {
		t.Fatalf("related routes tie returned %q, %d ms, %d samples, want b, 1000 ms, 5 samples", uid, ms, n)
	}
	plans = []Plan{{UID: "a"}, {UID: "b"}}
	states[0].InFlight, states[1].InFlight = 0, 0
	r.ObserveFirstOutput("a", "m", 500*time.Millisecond)
	if uid, ms, n := r.ShadowFirstOutput("m", "b", plans, states); uid != "a" || ms != 900 || n != 6 {
		t.Fatalf("cold routes returned %q, %d ms, %d samples, want a, 900 ms, 6 samples", uid, ms, n)
	}
}

func TestShadowFirstOutputWindowExpiresIndividualSamples(t *testing.T) {
	r := testRouter(t, Config{MaxCacheLoss: .1})
	plans, states := firstOutputCandidates()
	now := time.Unix(42, 0)
	r.firstOutput.now = func() time.Time { return now }
	r.ObserveFirstOutput("b", "m", 20*time.Second)
	now = now.Add(firstOutputWindow - time.Second)
	observeFirstOutputs(r, "a", "m", 5, 2*time.Second)
	observeFirstOutputs(r, "b", "m", 5, time.Second)

	now = now.Add(time.Second)
	if uid, _, _ := r.ShadowFirstOutput("m", "a", plans, states); uid != "a" {
		t.Fatalf("at exact TTL returned %q, want a", uid)
	}
	now = now.Add(time.Nanosecond)
	if uid, ms, n := r.ShadowFirstOutput("m", "a", plans, states); uid != "b" || ms != 1000 || n != 5 {
		t.Fatalf("after old sample expired got %q, %d ms, %d samples, want b, 1000 ms, 5 samples", uid, ms, n)
	}

	now = now.Add(firstOutputWindow)
	r.ObserveFirstOutput("b", "m", time.Second)
	if uid, _, _ := r.ShadowFirstOutput("m", "a", plans, states); uid != "" {
		t.Fatalf("after history expired returned %q", uid)
	}
	if len(r.firstOutput.byKey) != 1 {
		t.Fatalf("expired keys still retained: %d total", len(r.firstOutput.byKey))
	}
}

func TestShadowFirstOutputHistoryBoundedAndConcurrent(t *testing.T) {
	r := testRouter(t, Config{MaxCacheLoss: .1, MaxEntries: 2})
	plans, states := firstOutputCandidates()
	observeFirstOutputs(r, "a", "m", 5, 2*time.Second)
	observeFirstOutputs(r, "b", "m", 5, time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < firstOutputSamplesPerKey; i++ {
				r.ObserveFirstOutput("b", "m", time.Second)
				r.ShadowFirstOutput("m", "a", plans, states)
			}
		}()
	}
	wg.Wait()
	if uid, ms, n := r.ShadowFirstOutput("m", "a", plans, states); uid != "b" || ms != 1000 || n != firstOutputSamplesPerKey {
		t.Fatalf("bounded history returned %q, %d ms, %d samples", uid, ms, n)
	}

	r.ObserveFirstOutput("b", "different-model", time.Second)
	if len(r.firstOutput.byKey) != 2 || r.firstOutput.byKey[firstOutputKey{uid: "a", model: "m"}] != nil {
		t.Fatalf("new model did not evict the least recently observed key")
	}
}

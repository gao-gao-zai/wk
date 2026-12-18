package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/pool"
)

// Two real authority members, no upstream. The first holds all 39 permitted
// slots; the second has 16 distinct cold sticky sessions spread across A0
// and A1. Only A2 and A3 release one slot each after 400ms. Synthetic 35ms
// service holds model a brief burst, not production stream duration.
func BenchmarkSharedDispatchPressure(b *testing.B) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		b.Skip("isolated PostgreSQL required")
	}
	const model = "deepseek-v4.1-flash"
	const width = 16
	domain := fmt.Sprintf("dispatch-bench/%d/%d", os.Getpid(), time.Now().UnixNano())
	p, other := pool.New(""), pool.New("")
	p.SetMaxInFlight(3)
	var accounts []*auth.Auth
	allow := map[string]bool{}
	for i := range 95 {
		uid := fmt.Sprintf("A%02d", i)
		a := &auth.Auth{UID: uid, FilePath: "offline-" + uid + ".json"}
		p.Add(a)
		p.SetCredits(uid, 100000)
		accounts = append(accounts, a)
		if i < 13 {
			allow[uid] = true
		}
	}
	ctx := b.Context()
	for i, member := range []*pool.Pool{p, other} {
		store, err := coordination.OpenPostgres(ctx, dsn, domain)
		if err != nil {
			b.Fatal("open test authority")
		}
		b.Cleanup(func() { _ = store.Close() })
		if err := member.EnableShared(ctx, store, fmt.Sprintf("member-%d", i), func(string) (bool, error) { return true, nil }, i == 0); err != nil {
			b.Fatal(err)
		}
		if err := member.AttachSharedAuths(accounts); err != nil {
			b.Fatal(err)
		}
	}
	sess := routingSession(other)
	h := NewHandler(Config{Pool: other, Session: sess, CacheRouting: cacheroute.Config{WaitTimeout: 5 * time.Second, MaxPending: 8, MaxPendingTotal: 64, Salt: []byte("synthetic-shared-dispatch")}})
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	doc := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "synthetic"}}}
	type result struct {
		wait time.Duration
		ok   bool
	}
	var samples []time.Duration
	failures := 0
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		var holds, release []pool.Lease
		for i := range 13 {
			for slot := range 3 {
				uid := accounts[i].UID
				a, l, err := p.AcquireShared(model, pool.RouteRequest{}, nil, allow, uid, false)
				if err != nil || a == nil {
					b.Fatal("failed to occupy synthetic capacity", err)
				}
				if (i == 2 || i == 3) && slot == 0 {
					release = append(release, l)
				} else {
					holds = append(holds, l)
				}
			}
		}
		wave, cancel := context.WithTimeout(ctx, 15*time.Second)
		start := make(chan struct{})
		results := make(chan result, width)
		for worker := range width {
			id := h.sessionResolver.Resolve(routeNamespace(req), map[string]any{"conversation_id": fmt.Sprintf("session-%d", worker)}, doc, req.Header)
			primary := accounts[worker%2].UID
			sess.Bind(id.AccountKey(model), primary)
			go func() {
				<-start
				at := time.Now()
				c := h.beginResolvedChatRoute(req, id, model, doc, allow)
				c.recheck = func() (map[string]bool, error) { return allow, nil }
				a, err := c.acquire(wave, nil, allow)
				elapsed := time.Since(at)
				ok := err == nil && a != nil
				if a != nil {
					time.Sleep(35 * time.Millisecond)
					if c.release(a.UID) != nil || (a.UID != "A02" && a.UID != "A03") {
						ok = false
					}
				}
				lease, bound := sess.LookupLease(id.AccountKey(model))
				results <- result{elapsed, ok && bound && lease.UID == primary}
			}()
		}
		b.StartTimer()
		close(start)
		time.Sleep(400 * time.Millisecond)
		for _, l := range release {
			if p.ReleaseLease(l) != nil {
				b.Error("release failed")
			}
		}
		for range width {
			got := <-results
			samples = append(samples, got.wait)
			if !got.ok {
				failures++
			}
		}
		b.StopTimer()
		cancel()
		for _, l := range holds {
			if p.ReleaseLease(l) != nil {
				b.Fatal("holder cleanup failed")
			}
		}
		for _, s := range p.RoutingStates(model, nil) {
			if s.InFlight != 0 || s.Waiting != 0 {
				b.Fatal("leaked slot or ticket")
			}
		}
		if p.SharedError() != nil || other.SharedError() != nil {
			b.Fatal("authority error")
		}
	}
	cacheDispatchReportTimes(b, "all", samples)
	b.ReportMetric(float64(failures), "failures")
	b.ReportMetric(float64(len(samples)), "requests")
}

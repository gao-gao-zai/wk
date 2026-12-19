package server

import (
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/session"
)

// One member, real shared pool and binding rows. No HTTP, proxy, logging or
// model calls. Each worker owns a distinct healthy 32K primary. The reported
// samples end at acquisition; a wave also waits for all fenced releases.
func BenchmarkSharedPinnedAdmission(b *testing.B) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		b.Skip("isolated PostgreSQL required")
	}
	for _, width := range []int{1, 16} {
		b.Run(fmt.Sprintf("width_%d", width), func(b *testing.B) {
			const model = "deepseek-v4.1-flash"
			store, err := coordination.OpenPostgres(b.Context(), dsn, fmt.Sprintf("pin-bench/%d/%d", os.Getpid(), time.Now().UnixNano()))
			if err != nil {
				b.Fatal("open isolated store")
			}
			b.Cleanup(func() { _ = store.Close() })
			p := pool.New("")
			p.SetMaxInFlight(3)
			for i := range 95 {
				uid := fmt.Sprintf("A%02d", i)
				p.Add(&auth.Auth{UID: uid, FilePath: "offline-" + uid + ".json"})
				p.SetCredits(uid, 1000)
			}
			if err := p.EnableShared(b.Context(), store, "offline", func(string) (bool, error) { return true, nil }, true); err != nil {
				b.Fatal(err)
			}
			sess := session.New(session.Config{Available: p.AvailableUIDs, Healthy: p.HealthyUIDs, Salt: []byte("bench-routing"), Authority: store})
			h := NewHandler(Config{Pool: p, Session: sess, CacheRouting: cacheroute.Config{Salt: []byte("synthetic-pinned-routing")}})
			req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			docs := make([]map[string]any, width)
			ids := make([]session.Identity, width)
			for i := range width {
				uid := fmt.Sprintf("A%02d", i)
				docs[i] = map[string]any{"messages": []any{map[string]any{"role": "user", "content": "synthetic-" + uid}}}
				ids[i] = h.sessionResolver.Resolve(routeNamespace(req), map[string]any{"conversation_id": "pin-" + uid}, docs[i], req.Header)
				sess.Bind(ids[i].AccountKey(model), uid)
				h.cacheRouter.Observe(uid, h.cacheRouter.Build(routeNamespace(req), model, docs[i]), 32000, 32000, 0, true, 0, time.Second)
			}
			type sample struct {
				elapsed time.Duration
				ok      bool
			}
			times := make([]time.Duration, 0, width*b.N)
			b.ResetTimer()
			for range b.N {
				start := make(chan struct{})
				results := make(chan sample, width)
				for i := range width {
					go func() {
						want := fmt.Sprintf("A%02d", i)
						<-start
						now := time.Now()
						c := h.beginResolvedChatRoute(req, ids[i], model, docs[i], nil)
						c.recheck = func() (map[string]bool, error) { return nil, nil }
						a, err := c.acquire(b.Context(), nil, nil)
						d := time.Since(now)
						ok := err == nil && a != nil && a.UID == want && c.pinnedUID == want && c.lease.UID == want && c.wait == 0
						if a != nil && c.release(a.UID) != nil {
							ok = false
						}
						results <- sample{d, ok}
					}()
				}
				close(start)
				for range width {
					s := <-results
					if !s.ok {
						b.Error("unexpected wait, failure or account switch")
					}
					times = append(times, s.elapsed)
				}
			}
			b.StopTimer()
			for _, state := range p.RoutingStates(model, nil) {
				if state.Waiting != 0 || state.InFlight != 0 {
					b.Fatal("leaked capacity")
				}
			}
			if err := p.SharedError(); err != nil {
				b.Fatal(err)
			}
			cacheDispatchReportTimes(b, "claim", times)
			b.ReportMetric(float64(len(times)), "requests")
		})
	}
}

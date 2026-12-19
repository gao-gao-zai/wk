package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/pool"
)

func pinnedRouteFixture(t *testing.T, p *pool.Pool, a, b int) *chatRoute {
	return pinnedRouteWithBudget(t, p, a, b, 220*time.Millisecond, 220*time.Millisecond)
}

func pinnedRouteWithBudget(t *testing.T, p *pool.Pool, a, b int, ordinary, pinned time.Duration) *chatRoute {
	t.Helper()
	const model = "deepseek-v4.1-flash"
	sess := routingSession(p)
	h := newTestHandler(t, Config{Pool: p, Session: sess, CacheRouting: cacheroute.Config{
		WaitTimeout: ordinary, PinnedWaitTimeout: pinned, MaxCacheLoss: .1, MaxCandidates: 1, MaxPending: 1,
		InitialPrefillTPS: 1e6, // Even a cold move could fit the budget without a hard pin.
	}})
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	doc := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "test"}}}
	id := h.sessionResolver.Resolve(routeNamespace(req), map[string]any{"conversation_id": "pin"}, doc, req.Header)
	sess.Bind(id.AccountKey(model), "A")
	trace := h.cacheRouter.Build(routeNamespace(req), model, doc)
	h.cacheRouter.Observe("A", trace, a, a, 0, true, 0, 10*time.Second)
	if b > 0 {
		h.cacheRouter.Observe("B", trace, b, b, 0, true, 0, time.Second)
	}
	return h.beginResolvedChatRoute(req, id, model, doc, nil)
}

func TestCachePinBoundaryAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b int
		want string
	}{
		{"below boundary allows a warm switch", 24399, 24399, "B"},
		{"exact boundary allows a warm switch", 24400, 24400, "B"},
		{"busy primary outside shortlist", 24401, 24000, ""},
		{"no cold fallback", 32000, 0, ""},
		{"no warm fallback", 32000, 32000, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := routingPool()
			p.SetMaxInFlight(1)
			p.Acquire("A")
			defer p.Release("A")
			c := pinnedRouteFixture(t, p, tc.a, tc.b)
			acct, err := c.acquire(t.Context(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if acct != nil {
				got = acct.UID
				defer c.release(got)
			}
			if got != tc.want || c.lease.UID != "A" {
				t.Fatalf("got %q, binding %q, want %q", got, c.lease.UID, tc.want)
			}
			if got != "" {
				sent := time.Now()
				c.success(&chatStat{uid: got, start: sent}, sent, false)
				if l, ok := c.h.cfg.Session.LookupLease(c.key); !ok || l.UID != got {
					t.Fatalf("successful switch at boundary did not persist: %+v", l)
				}
			}
			if got == "" && (c.queueReason != context.DeadlineExceeded.Error() || c.wait < 200*time.Millisecond) {
				t.Fatalf("did not wait for A: %q %v", c.queueReason, c.wait)
			}
			awaitRouteQueue(t, p, "A", 0)
		})
	}
}

func TestCachePinRecheckAndRetry(t *testing.T) {
	p := routingPool()
	p.SetMaxInFlight(1)
	c := pinnedRouteFixture(t, p, 32000, 40000)
	acct, err := c.acquire(t.Context(), nil, nil)
	if err != nil || acct == nil || acct.UID != "A" {
		t.Fatal("did not keep healthy binding outside shortlist", err)
	}
	if err := c.release("A"); err != nil {
		t.Fatal(err)
	}
	if acct, err := c.acquire(t.Context(), map[string]bool{"A": true}, nil); err != nil || acct != nil {
		t.Fatal("retry rotated away from A", err)
	}
	p.Acquire("A")
	defer p.Release("A")
	c = pinnedRouteFixture(t, p, 32000, 32000)
	checks := 0
	c.recheck = func() (map[string]bool, error) {
		checks++
		if checks == 1 {
			return nil, nil
		}
		return map[string]bool{"B": true}, nil
	}
	if acct, err := c.acquire(t.Context(), nil, nil); err != nil || acct != nil || checks < 3 {
		t.Fatal("authorization change bypassed pin or recheck", err, checks)
	}
	awaitRouteQueue(t, p, "A", 0)
}

func TestCachePinHTTP(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			p := routingPool()
			p.SetMaxInFlight(1)
			sess := routingSession(p)
			sess.Bind(testScopedChatKey("c", "glm-5.2"), "A")
			calls := 0
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				calls++
				if authz != "Bearer at-A" {
					t.Error("dispatched to alternate account")
				}
				if calls > 1 {
					return 402, `{"msg":"余额不足"}`, false
				}
				return 200, strings.ReplaceAll(routingSSE, "10000", "32000"), true
			})
			h := newTestHandler(t, Config{Pool: p, Session: sess, Upstream: up, CacheRouting: cacheroute.Config{WaitTimeout: 40 * time.Millisecond, PinnedWaitTimeout: 40 * time.Millisecond}})
			send := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(routingBody)))
				return rec
			}
			if send().Code != http.StatusOK {
				t.Fatal("warmup failed")
			}
			if !retry {
				p.Acquire("A")
				defer p.Release("A")
			}
			rec := send()
			if rec.Code != http.StatusServiceUnavailable || (!retry && (calls != 1 || !strings.Contains(rec.Body.String(), "cache_account_unavailable"))) || (retry && calls != 2) {
				t.Fatalf("status=%d calls=%d body=%s", rec.Code, calls, rec.Body)
			}
		})
	}
}

func TestCachePinShared(t *testing.T) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	store, err := coordination.OpenPostgres(t.Context(), dsn, fmt.Sprintf("cache-pin/%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	p := pool.New("")
	p.SetMaxInFlight(1)
	for _, uid := range []string{"A", "B"} {
		p.Add(&auth.Auth{UID: uid, FilePath: "offline-" + uid + ".json"})
		p.SetCredits(uid, 1000)
	}
	if err := p.EnableShared(t.Context(), store, "offline", func(string) (bool, error) { return true, nil }, true); err != nil {
		t.Fatal(err)
	}
	c := pinnedRouteFixture(t, p, 32000, 32000)
	a, hold, err := p.AcquireShared(c.model, pool.RouteRequest{}, nil, nil, "A", false)
	if err != nil || a == nil {
		t.Fatal("could not occupy A", err)
	}
	if acct, err := c.acquire(t.Context(), nil, nil); err != nil || acct != nil || c.queueReason != context.DeadlineExceeded.Error() {
		t.Fatal("shared timeout switched accounts", err, c.queueReason)
	}
	if err := p.ReleaseLease(hold); err != nil {
		t.Fatal(err)
	}
	next := pinnedRouteFixture(t, p, 32000, 32000)
	if acct, err := next.acquire(t.Context(), nil, nil); err != nil || acct == nil || acct.UID != "A" {
		t.Fatal("could not reacquire A", err)
	}
	if err := next.release("A"); err != nil {
		t.Fatal(err)
	}
	for _, s := range p.RoutingStates(c.model, nil) {
		if s.Waiting != 0 || s.InFlight != 0 {
			t.Fatal("leaked shared capacity")
		}
	}
}

func TestCachePinFullQueueAndPrimaryRelease(t *testing.T) {
	p := routingPool()
	p.SetMaxInFlight(1)
	first := pinnedRouteFixture(t, p, 32000, 32000)
	second := pinnedRouteFixture(t, p, 32000, 32000)
	p.Acquire("A")
	done := make(chan string, 1)
	go func() {
		acct, err := first.acquire(t.Context(), nil, nil)
		if err != nil || acct == nil {
			done <- "failed"
			return
		}
		if first.release(acct.UID) != nil {
			done <- "release failed"
			return
		}
		done <- acct.UID
	}()
	awaitRouteQueue(t, p, "A", 1)
	acct, err := second.acquire(t.Context(), nil, nil)
	p.Release("A")
	if got := <-done; got != "A" {
		t.Fatalf("first waiter got %q after release", got)
	}
	if err != nil || acct != nil || second.queueReason != pool.ErrWaitQueueFull.Error() {
		t.Fatalf("queue full should not rotate: %v %v %q", acct != nil, err, second.queueReason)
	}
	awaitRouteQueue(t, p, "A", 0)
}

func TestCachePinSoftReservationUsesExecutableAlternatives(t *testing.T) {
	for _, tc := range []struct {
		name                                          string
		queued, changeScope, removePin, revoke, tried bool
	}{
		{name: "ready primary"},
		{name: "queued primary", queued: true},
		{name: "scope changes but retains pin", queued: true, changeScope: true},
		{name: "scope removes pin", queued: true, removePin: true},
		{name: "scope revoked", queued: true, revoke: true},
		{name: "tried pin", tried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := routingPool()
			p.SetMaxInFlight(3)
			c := pinnedRouteFixture(t, p, 128, 32000)
			if c.pinnedUID != "A" {
				t.Fatal("strong B match did not retain existing binding")
			}
			hot := pool.RouteRequest{Tenant: "hot", Session: "other", Prefix: "prior"}
			if p.PickAndAcquireByUIDForRoute("A", c.model, hot, nil, nil) == nil {
				t.Fatal("could not seed hot reservation")
			}
			p.NoteRouteSuccess("A", hot, time.Second)
			p.ReleaseRoute("A", hot)
			holds := 2
			if tc.queued {
				holds++
			}
			for i := 0; i < holds; i++ {
				if !p.Acquire("A") {
					t.Fatal("could not occupy primary")
				}
			}
			defer func() {
				for i := 0; i < holds; i++ {
					p.Release("A")
				}
				for _, state := range p.RoutingStates(c.model, nil) {
					if state.InFlight != 0 || state.Waiting != 0 {
						t.Error("leaked capacity or queue ticket")
					}
				}
			}()
			checks := 0
			c.recheck = func() (map[string]bool, error) {
				checks++
				if checks == 2 && tc.queued {
					p.Release("A")
					holds--
				}
				if checks >= 2 {
					if tc.revoke {
						return nil, pool.ErrRouteScopeRevoked
					}
					if tc.removePin {
						return map[string]bool{"B": true}, nil
					}
					if tc.changeScope {
						return map[string]bool{"A": true}, nil
					}
				}
				return nil, nil
			}
			var tried map[string]bool
			if tc.tried {
				tried = map[string]bool{"A": true}
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			acct, err := c.acquire(ctx, tried, nil)
			if tc.revoke {
				if !errors.Is(err, pool.ErrRouteScopeRevoked) || acct != nil {
					t.Fatalf("revocation lost: account=%v err=%v", acct != nil, err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if tc.removePin || tc.tried {
				if acct != nil {
					_ = c.release(acct.UID)
					t.Fatal("used an excluded account or switched away from pin")
				}
			} else {
				if acct == nil || acct.UID != "A" {
					t.Fatalf("non-executable B blocked reserved A: queue=%q", c.queueReason)
				}
				if err := c.release(acct.UID); err != nil {
					t.Fatal(err)
				}
			}
			if checks > 5 || c.lease.UID != "A" {
				t.Fatalf("scope recheck loop or changed binding: checks=%d binding=%q", checks, c.lease.UID)
			}
		})
	}
}

func TestCachePinSoftReservationShared(t *testing.T) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprintf("queued=%t", queued), func(t *testing.T) {
			store, err := coordination.OpenPostgres(t.Context(), dsn, fmt.Sprintf("cache-pin-reserved/%d", time.Now().UnixNano()))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			p := pool.New("")
			p.SetMaxInFlight(3)
			for _, uid := range []string{"A", "B"} {
				p.Add(&auth.Auth{UID: uid, FilePath: "offline-" + uid + ".json"})
				p.SetCredits(uid, 1000)
			}
			if err := p.EnableShared(t.Context(), store, "offline", func(string) (bool, error) { return true, nil }, true); err != nil {
				t.Fatal(err)
			}
			c := pinnedRouteFixture(t, p, 128, 32000)
			hot := pool.RouteRequest{Tenant: "hot", Session: "other", Prefix: "prior"}
			acct, warm, err := p.AcquireShared(c.model, hot, nil, nil, "A", true)
			if err != nil || acct == nil {
				t.Fatal("could not seed hot reservation", err)
			}
			p.NoteRouteSuccess("A", hot, time.Second)
			if err := p.ReleaseLease(warm); err != nil {
				t.Fatal(err)
			}
			var holds []pool.Lease
			defer func() {
				for _, lease := range holds {
					if err := p.ReleaseLease(lease); err != nil {
						t.Error(err)
					}
				}
				for _, state := range p.RoutingStates(c.model, nil) {
					if state.InFlight != 0 || state.Waiting != 0 {
						t.Error("leaked shared capacity or queue ticket")
					}
				}
			}()
			count := 2
			if queued {
				count++
			}
			for i := 0; i < count; i++ {
				acct, lease, err := p.AcquireShared(c.model, pool.RouteRequest{}, nil, nil, "A", false)
				if err != nil || acct == nil {
					t.Fatal("could not occupy primary", err)
				}
				holds = append(holds, lease)
			}
			type result struct {
				acct *auth.Auth
				err  error
			}
			done := make(chan result, 1)
			go func() {
				acct, err := c.acquire(t.Context(), nil, nil)
				done <- result{acct, err}
			}()
			if queued {
				awaitRouteQueue(t, p, "A", 1)
				if err := p.ReleaseLease(holds[len(holds)-1]); err != nil {
					t.Fatal(err)
				}
				holds = holds[:len(holds)-1]
			}
			got := <-done
			if got.err != nil || got.acct == nil || got.acct.UID != "A" {
				t.Fatalf("non-executable B blocked reserved shared A: err=%v queue=%q", got.err, c.queueReason)
			}
			if err := c.release(got.acct.UID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

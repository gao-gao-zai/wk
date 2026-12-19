package server

import (
	"context"
	"errors"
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

const coldAdmissionModel = "deepseek-v4.1-flash"

type coldAdmissionFixture struct {
	handlers []*Handler
	pools    []*pool.Pool
}

// The PostgreSQL variant uses two independent pool and binding authorities in
// one fresh domain. All accounts and credentials are synthetic; no upstream is
// configured or called. Reuse the existing isolated-test DSN convention.
func newColdAdmissionFixture(t *testing.T, shared bool) coldAdmissionFixture {
	t.Helper()
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if shared && dsn == "" {
		t.Skip("WB2API_TEST_POSTGRES_DSN is required for isolated PostgreSQL")
	}
	p := pool.New("")
	p.SetMaxInFlight(3)
	var accounts []*auth.Auth
	for i := range 25 {
		uid := fmt.Sprintf("cold-%02d", i)
		a := &auth.Auth{UID: uid, FilePath: "synthetic-" + uid + ".json"}
		accounts = append(accounts, a)
		p.Add(a)
		p.SetCredits(uid, 100000)
	}
	f := coldAdmissionFixture{pools: []*pool.Pool{p, p}}
	if shared {
		f.pools[1] = pool.New("")
		f.pools[1].SetMaxInFlight(3)
	}
	domain := fmt.Sprintf("cold-admission/%d/%d", os.Getpid(), time.Now().UnixNano())
	var localSession *session.Router
	for i, member := range f.pools {
		var authority session.SharedAuthority
		if shared {
			store, err := coordination.OpenPostgres(t.Context(), dsn, domain)
			if err != nil {
				t.Fatal("open isolated authority")
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := member.EnableShared(t.Context(), store, fmt.Sprintf("cold-member-%d", i), func(string) (bool, error) { return true, nil }, i == 0); err != nil {
				t.Fatal(err)
			}
			if err := member.AttachSharedAuths(accounts); err != nil {
				t.Fatal(err)
			}
			authority = store
		}
		sess := localSession
		if shared || sess == nil {
			sess = session.New(session.Config{Authority: authority, Available: member.AvailableUIDs, Healthy: member.HealthyUIDs, Salt: []byte("synthetic-cold-admission")})
			localSession = sess
		}
		f.handlers = append(f.handlers, NewHandler(Config{Pool: member, Session: sess, CacheRouting: cacheroute.Config{
			WaitTimeout: 2 * time.Second, MaxPending: 32, MaxPendingTotal: 64,
			Salt: []byte("synthetic-cold-admission"),
		}}))
	}
	return f
}

func coldAdmissionDoc(content string) map[string]any {
	return map[string]any{"messages": []any{map[string]any{"role": "user", "content": content}}}
}

func coldAdmissionBegin(h *Handler, raw string, doc map[string]any, allow map[string]bool) *chatRoute {
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	original := doc
	if raw != "" {
		original = map[string]any{"conversation_id": raw}
	}
	id := h.sessionResolver.Resolve(routeNamespace(req), original, doc, req.Header)
	return h.beginResolvedChatRoute(req, id, coldAdmissionModel, doc, allow)
}

type coldAdmissionResult struct {
	route *chatRoute
	uid   string
	err   error
}

// Every begin must have finished before this barrier opens. Successful leases
// stay held until the caller has inspected the entire wave, so distinct-account
// assertions cannot pass merely because an earlier request already released.
func coldAdmissionWave(t *testing.T, routes []*chatRoute, allow map[string]bool) []coldAdmissionResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan coldAdmissionResult, len(routes))
	for _, route := range routes {
		go func() {
			<-start
			a, err := route.acquire(ctx, nil, allow)
			got := coldAdmissionResult{route: route, err: err}
			if a != nil {
				got.uid = a.UID
			}
			done <- got
		}()
	}
	close(start)
	results := make([]coldAdmissionResult, 0, len(routes))
	for range routes {
		results = append(results, <-done)
	}
	t.Cleanup(func() { coldAdmissionRelease(t, results) })
	return results
}

func coldAdmissionRelease(t *testing.T, results []coldAdmissionResult) {
	t.Helper()
	for i := range results {
		if results[i].uid != "" {
			if err := results[i].route.release(results[i].uid); err != nil {
				t.Error("release synthetic admission", err)
			}
			results[i].uid = ""
		}
	}
}

func (f coldAdmissionFixture) assertIdle(t *testing.T) {
	t.Helper()
	for _, p := range f.pools {
		for _, state := range p.RoutingStates(coldAdmissionModel, nil) {
			if state.InFlight != 0 || state.Waiting != 0 {
				t.Fatalf("residual capacity: uid=%s in_flight=%d waiting=%d", state.UID, state.InFlight, state.Waiting)
			}
		}
		if err := p.SharedError(); err != nil {
			t.Fatal("shared authority failed", err)
		}
	}
}

func TestColdAdmission(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "local"
		if shared {
			name = "postgres-two-members"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("prepared-distinct-sessions", func(t *testing.T) {
				f := newColdAdmissionFixture(t, shared)
				var routes []*chatRoute
				for i := range 20 {
					h := f.handlers[i%len(f.handlers)]
					routes = append(routes, coldAdmissionBegin(h, fmt.Sprintf("fresh-%02d", i), coldAdmissionDoc(fmt.Sprintf("distinct synthetic task %02d", i)), nil))
				}
				results := coldAdmissionWave(t, routes, nil)
				seen := map[string]bool{}
				for _, got := range results {
					if got.err != nil || got.uid == "" {
						t.Fatalf("cold admission failed: uid=%q err=%v", got.uid, got.err)
					}
					if got.route.lease.UID != got.uid || seen[got.uid] {
						t.Fatalf("cold sessions collided or used an alternate: uid=%q primary=%q duplicate=%t", got.uid, got.route.lease.UID, seen[got.uid])
					}
					bound, ok := got.route.h.cfg.Session.LookupLease(got.route.key)
					if !ok || bound != got.route.lease {
						t.Fatal("admission did not publish its exact binding generation")
					}
					seen[got.uid] = true
				}
				coldAdmissionRelease(t, results)
				f.assertIdle(t)
			})

			t.Run("same-session-same-generation", func(t *testing.T) {
				f := newColdAdmissionFixture(t, shared)
				doc := coldAdmissionDoc("same synthetic task")
				routes := []*chatRoute{coldAdmissionBegin(f.handlers[0], "same", doc, nil), coldAdmissionBegin(f.handlers[1], "same", doc, nil)}
				results := coldAdmissionWave(t, routes, nil)
				for _, got := range results {
					if got.err != nil || got.uid == "" || got.uid != got.route.lease.UID {
						t.Fatalf("same-session acquire: uid=%q primary=%q err=%v", got.uid, got.route.lease.UID, got.err)
					}
				}
				if results[0].uid != results[1].uid || routes[0].lease != routes[1].lease || routes[0].lease.Version == 0 {
					t.Fatal("same key acquired different account or binding generation")
				}
				coldAdmissionRelease(t, results)
				f.assertIdle(t)
			})

			t.Run("legacy-and-automatic-prefix", func(t *testing.T) {
				f := newColdAdmissionFixture(t, shared)
				h := f.handlers[0]
				h.cfg.Session.Bind("legacy-synthetic", "cold-24")
				legacy := coldAdmissionBegin(h, "legacy-synthetic", coldAdmissionDoc("legacy synthetic task"), nil)
				results := coldAdmissionWave(t, []*chatRoute{legacy}, nil)
				if results[0].err != nil || results[0].uid != "cold-24" || legacy.lease.UID != "cold-24" {
					t.Fatalf("lost legacy binding: uid=%q primary=%q err=%v", results[0].uid, legacy.lease.UID, results[0].err)
				}
				coldAdmissionRelease(t, results)

				doc := coldAdmissionDoc("automatic synthetic opening")
				prefix := coldAdmissionBegin(h, "", doc, nil)
				first := coldAdmissionWave(t, []*chatRoute{prefix}, nil)
				if first[0].err != nil || first[0].uid == "" || prefix.lease.UID != first[0].uid || prefix.source != "prefix" {
					t.Fatal("automatic prefix was not admitted with a binding")
				}
				coldAdmissionRelease(t, first)
				appended := coldAdmissionDoc("automatic synthetic opening")
				appended["messages"] = append(appended["messages"].([]any), map[string]any{"role": "assistant", "content": "synthetic reply"}, map[string]any{"role": "user", "content": "synthetic followup"})
				next := coldAdmissionBegin(f.handlers[1], "", appended, nil)
				second := coldAdmissionWave(t, []*chatRoute{next}, nil)
				if second[0].err != nil || second[0].uid != prefix.lease.UID || next.lease != prefix.lease {
					t.Fatal("appending history changed automatic prefix binding")
				}
				coldAdmissionRelease(t, second)
				f.assertIdle(t)
			})

			t.Run("cancel-before-admission", func(t *testing.T) {
				f := newColdAdmissionFixture(t, shared)
				c := coldAdmissionBegin(f.handlers[0], "cancelled-synthetic", coldAdmissionDoc("cancelled synthetic task"), nil)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				a, err := c.acquire(ctx, nil, nil)
				if a != nil {
					_ = c.release(a.UID)
				}
				if a != nil || !errors.Is(err, context.Canceled) {
					t.Fatal("cancelled request acquired capacity", err)
				}
				if _, ok := c.h.cfg.Session.LookupLease(c.key); ok {
					t.Fatal("cancelled cold request left a new binding")
				}
				f.assertIdle(t)
			})

			t.Run("scope-narrows-after-begin", func(t *testing.T) {
				f := newColdAdmissionFixture(t, shared)
				c := coldAdmissionBegin(f.handlers[0], "narrowed-synthetic", coldAdmissionDoc("scope synthetic task"), nil)
				allow := map[string]bool{"cold-24": true}
				c.recheck = func() (map[string]bool, error) { return allow, nil }
				results := coldAdmissionWave(t, []*chatRoute{c}, nil)
				if results[0].err != nil || results[0].uid != "cold-24" || c.lease.UID != "cold-24" {
					t.Fatalf("scope narrowing used unauthorized account: uid=%q primary=%q err=%v", results[0].uid, c.lease.UID, results[0].err)
				}
				coldAdmissionRelease(t, results)
				f.assertIdle(t)
			})
		})
	}
}

func TestColdAdmissionNewPrefixBeforeAcquire(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			f := newColdAdmissionFixture(t, shared)
			h := f.handlers[0]
			route := coldAdmissionBegin(h, "new-prefix", coldAdmissionDoc("new prefix"), nil)
			if !route.firstPending {
				t.Fatal("first assignment was not deferred")
			}
			h.cacheRouter.Observe("cold-24", route.trace, 32000, 32000, 0, true, 0, time.Second)
			a, err := route.acquire(t.Context(), nil, nil)
			if err != nil || a == nil || a.UID != "cold-24" || route.pinnedUID != a.UID || route.lease.UID != a.UID {
				t.Fatal("new high-value cache owner was ignored", err)
			}
			if err = route.release(a.UID); err != nil {
				t.Fatal(err)
			}
			retry, err := route.acquire(t.Context(), map[string]bool{a.UID: true}, nil)
			if retry != nil || err != nil {
				t.Fatal("new pin allowed retry on a different account", err)
			}
			f.assertIdle(t)
		})
	}
}

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

func checkAdmissionReleased(t *testing.T, p *pool.Pool) {
	t.Helper()
	for _, s := range p.RoutingStates("deepseek-v4.1-flash", nil) {
		if s.Waiting != 0 || s.InFlight != 0 {
			t.Fatalf("account %q leaked in-flight=%d or queue=%d", s.UID, s.InFlight, s.Waiting)
		}
	}
}

func TestCachePinAbsoluteBudget(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		age, release, cancel, elapsed time.Duration
		changeScope, success          bool
	}{
		{"slot ready after ordinary cutoff", 2 * time.Second, 7 * time.Second, 0, 7 * time.Second, false, true},
		{"release at 14.9 seconds", 0, 14900 * time.Millisecond, 0, 14900 * time.Millisecond, false, true},
		{"release after 15 seconds", 0, 15100 * time.Millisecond, 0, 15 * time.Second, false, false},
		{"scope change cannot reset deadline", 11 * time.Second, 0, 0, 4 * time.Second, true, false},
		{"already expired even if idle", 15 * time.Second, 0, 0, 0, false, false},
		{"caller wins", 0, 0, 1500 * time.Millisecond, 1500 * time.Millisecond, false, false},
		{"wait full pin budget", 0, 0, 0, 15 * time.Second, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the handler's process-lifetime maintenance loop outside
			// the virtual clock used for this request.
			p := routingPool()
			p.SetMaxInFlight(1)
			c := pinnedRouteWithBudget(t, p, 128, 24401, 0, 0)
			synctest.Test(t, func(t *testing.T) {
				c.started = time.Now()
				if c.pinnedUID != "A" || c.strongest != 24401 || c.h.cacheRouter.Config().WaitTimeout != 5*time.Second || c.pinDeadline().Sub(c.started) != 15*time.Second {
					t.Fatal("wrong strongest prefix, binding or default budgets")
				}
				held := tc.age < 15*time.Second
				if held && !p.Acquire("A") {
					t.Fatal("failed to hold primary")
				}
				ctx := t.Context()
				if tc.cancel > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.cancel)
					defer cancel()
				}
				checks := 0
				c.recheck = func() (map[string]bool, error) {
					checks++
					if tc.changeScope && checks > 1 {
						if checks == 2 {
							time.Sleep(time.Second)
						}
						return map[string]bool{"A": true}, nil
					}
					return nil, nil
				}
				time.Sleep(tc.age)
				if tc.release > 0 {
					time.AfterFunc(tc.release, func() { p.Release("A") })
				}
				start := time.Now()
				a, err := c.acquire(ctx, nil, nil)
				if d := time.Since(start); d != tc.elapsed {
					t.Fatalf("waited %v instead of %v", d, tc.elapsed)
				}
				if tc.cancel > 0 {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("caller deadline lost: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if tc.changeScope && checks < 3 {
					t.Fatal("scope change not exercised")
				}
				if (a != nil) != tc.success || a != nil && a.UID != "A" {
					t.Fatalf("wrong grant: success=%v reason=%q", a != nil, c.queueReason)
				}
				if a != nil {
					if err := c.release(a.UID); err != nil {
						t.Fatal(err)
					}
				} else if tc.cancel == 0 && (c.queueReason != context.DeadlineExceeded.Error() || c.reason != "cache_account_unavailable") {
					t.Fatal("pin timeout was not classified", c.queueReason, c.reason)
				}
				if tc.release > tc.elapsed {
					time.Sleep(tc.release - tc.elapsed + time.Millisecond)
				}
				if held && tc.release == 0 {
					p.Release("A")
				}
				if tc.elapsed > 0 && (c.queueSample.UID != "A" || c.queueSample.InFlight != 1 || c.queueSample.Ahead != 0 || c.queueSample.Deadline.After(c.pinDeadline())) {
					t.Fatalf("missing or incorrect queue sample: %+v", c.queueSample)
				}
				checkAdmissionReleased(t, p)
			})
		})
	}
}

func TestCachePinAfterSelection(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		proxy, prepare, model time.Duration
		want                  int
	}{
		{"late proxy cannot dispatch", 20 * time.Second, 0, 0, http.StatusServiceUnavailable},
		{"capture crosses deadline after proxy", 14 * time.Second, time.Second, 0, http.StatusServiceUnavailable},
		{"generation outlives pin deadline", 14 * time.Second, 0, 4 * time.Second, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := routingPool()
			sess := routingSession(p)
			sess.Bind(testScopedChatKey("c", "glm-5.2"), "A")
			count := 0
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				count++
				if authz != "Bearer at-A" {
					t.Error("lost pinned account")
				}
				if count > 1 {
					time.Sleep(tc.model)
				}
				return 200, strings.ReplaceAll(routingSSE, "10000", "32000"), true
			})
			up.DialProxy = func(string, string) (*url.URL, error) {
				if count > 0 {
					time.Sleep(tc.proxy)
				}
				return nil, nil
			}
			store := new(captureRequestLogStore)
			h := newTestHandler(t, Config{Pool: p, Session: sess, Upstream: up, RequestLogStore: store})
			if tc.prepare > 0 {
				// The default capture manager installs its own observer. In
				// this case substitute a deliberately slow observer instead.
				h.requestCapture.mu.Lock()
				h.requestCapture.initLocked()
				h.requestCapture.enabled = false
				h.requestCapture.mu.Unlock()
			}
			synctest.Test(t, func(t *testing.T) {
				serve := func(o *inference.Observation) *httptest.ResponseRecorder {
					rec := httptest.NewRecorder()
					req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(strings.Replace(routingBody, "{", `{"stream":true,`, 1)))
					ctx := inference.WithObservation(req.Context(), o)
					if tc.prepare > 0 {
						ctx = upstream.WithChatObserver(ctx, func(event upstream.ChatObservation) {
							if count == 1 && event.Phase == "request" {
								time.Sleep(tc.prepare)
							}
						})
					}
					h.ServeHTTP(rec, req.WithContext(ctx))
					return rec
				}
				if serve(new(inference.Observation)).Code != 200 {
					t.Fatal("warmup failed")
				}
				o := new(inference.Observation)
				started := time.Now()
				rec := serve(o)
				if tc.want != 200 && time.Since(started) != 15*time.Second {
					t.Fatalf("pre-dispatch work held the caller for %v", time.Since(started))
				}
				// The synchronous manager may finish after the caller leaves.
				// Advance the fake clock and verify it never initiates a POST.
				if remaining := tc.proxy - time.Since(started); remaining > 0 {
					time.Sleep(remaining + time.Millisecond)
					synctest.Wait()
				}
				if rec.Code != tc.want || len(store.records) != 2 || o.Snapshot().Release != inference.Confirmed {
					t.Fatalf("status=%d release=%+v", rec.Code, o.Snapshot())
				}
				if tc.want == http.StatusOK {
					if count != 2 || !strings.Contains(rec.Body.String(), "[DONE]") {
						t.Fatal("interrupted already admitted stream")
					}
				} else if count != 1 || store.records[1].UpstreamAttempts != 0 || !strings.Contains(rec.Body.String(), "cache_account_unavailable") {
					t.Fatalf("late send or incorrect error: calls=%d body=%s", count, rec.Body)
				}
				checkAdmissionReleased(t, p)
			})
		})
	}
}

func TestWorkBuddyOutputShadowAfterConfirmedStreams(t *testing.T) {
	p := routingPool()
	sess := routingSession(p)
	const model = "glm-5.2"
	sess.Bind(testScopedChatKey("c", model), "A")
	const stop = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 200, strings.Replace(routingSSE, "data: [DONE]", stop+"data: [DONE]", 1), true
	})
	h := newTestHandler(t, Config{Pool: p, Session: sess, Upstream: up})
	for range 5 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(strings.Replace(routingBody, "{", `{"stream":true,`, 1))))
		if rec.Code != 200 {
			t.Fatal("stream failed", rec.Code)
		}
		h.cacheRouter.ObserveFirstOutput("B", model, 20*time.Second)
	}
	// Cold admission prefers B by recency. Even a much faster A is advisory.
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	doc := map[string]any{"stream": true, "messages": []any{map[string]any{"role": "user", "content": "other independent request"}}}
	c := h.beginChatRoute(req, "brand-new", "conversation_id", model, doc, nil)
	if !c.firstPending {
		t.Fatal("no cold placement")
	}
	a, err := c.acquire(t.Context(), nil, nil)
	if err != nil || a == nil {
		t.Fatal("admission", err)
	}
	if err := c.release(a.UID); err != nil {
		t.Fatal(err)
	}
	if c.lease.UID != "B" || a.UID != "B" || c.firstRank.uid != "A" || c.firstRank.samples != 5 {
		t.Fatalf("failed to compare or changed real allocation: actual=%q lease=%q suggestion=%+v", a.UID, c.lease.UID, c.firstRank)
	}
	if !strings.Contains(c.admissionLogFields(), "time_shadow_hash="+h.cacheRouter.Hash("A")) {
		t.Fatal("missing shadow evidence")
	}
	checkAdmissionReleased(t, p)
}

func TestCachePinBudgetCap(t *testing.T) {
	r, err := cacheroute.New(cacheroute.Config{PinnedWaitTimeout: time.Minute})
	if err != nil || r.Config().PinnedWaitTimeout != 15*time.Second {
		t.Fatal("unbounded pin interval", err)
	}
}

func TestCachePinAppearsBehindQueue(t *testing.T) {
	// A is the existing owner. B is cold and would ordinarily become
	// available after the short grace period. A large match appears while
	// queued, before either A or B can be dispatched.
	for _, alternate := range []bool{true, false} {
		name := "primary released first"
		if alternate {
			name = "cold alternative acquired first"
		}
		t.Run(name, func(t *testing.T) {
			p := routingPool()
			p.SetMaxInFlight(1)
			c := pinnedRouteWithBudget(t, p, 10000, 0, 0, 0)
			if c.pinnedUID != "" || c.primaryEstimate != 10000 {
				t.Fatal("not an ordinary starting route")
			}
			synctest.Test(t, func(t *testing.T) {
				c.started = time.Now()
				if !p.Acquire("A") {
					t.Fatal("cannot occupy A")
				}
				time.AfterFunc(20*time.Millisecond, func() {
					c.h.cacheRouter.Observe("A", c.trace, 32000, 32000, 0, true, 0, time.Second)
				})
				release := 70 * time.Millisecond
				if alternate {
					release = 7 * time.Second
				}
				time.AfterFunc(release, func() { p.Release("A") })
				a, err := c.acquire(t.Context(), nil, nil)
				if err != nil || a == nil || a.UID != "A" || c.pinnedUID != "A" || c.strongest != 32000 || c.entryBest != 10000 || c.predicted != 32000 || time.Since(c.started) != release {
					t.Fatalf("late match lost: err=%v pin=%q predicted=%d elapsed=%v", err, c.pinnedUID, c.predicted, time.Since(c.started))
				}
				if err := c.release("A"); err != nil {
					t.Fatal(err)
				}
				if retry, err := c.acquire(t.Context(), map[string]bool{"A": true}, nil); err != nil || retry != nil {
					t.Fatal("late pin allowed a replay")
				}
				checkAdmissionReleased(t, p)
			})
		})
	}
}

func TestCachePinMissingCandidateCannotRebind(t *testing.T) {
	p := routingPool()
	h := newTestHandler(t, Config{Pool: p, Session: routingSession(p)})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	doc := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "cold"}}}
	c := h.beginChatRoute(req, "new", "conversation_id", "glm-5.3-flash", doc, nil)
	if !c.firstPending {
		t.Fatal("expected deferred first assignment")
	}
	// Model the moment after the pool transaction observed a new B match
	// and before binding resolution rechecks the candidate list.
	c.pinnedUID, c.strongest = "B", 32000
	c.firstPending = false
	p.CooldownModel("B", c.model, time.Hour, "offline")
	c.resolveBinding(t.Context(), p.RoutingStates(c.model, nil), nil, "B", false)
	a, err := c.acquire(t.Context(), nil, nil)
	if err != nil || a != nil || c.pinnedUID != "B" {
		t.Fatalf("invalid cold fallback: %v, pin=%q", err, c.pinnedUID)
	}
	if _, ok := h.cfg.Session.LookupLease(c.key); ok {
		t.Fatal("unrelated account became primary")
	}
	checkAdmissionReleased(t, p)
}

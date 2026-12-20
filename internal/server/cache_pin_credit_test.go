package server

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
)

func TestCachePinCreditRefusal(t *testing.T) {
	const exhausted = `{"error":{"data":{"code":14018,"msg":"额度已用尽"}}}`
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		maxAttempts int
		stream      bool
		failNext    bool
		want        string
	}{
		{"confirmed", 429, exhausted, 3, false, false, "AAB"},
		{"stream", 429, exhausted, 3, true, false, "AAB"},
		{"indented", 429, `{"data":{"code": "14018"}}`, 3, false, false, "AAB"},
		{"payment with code", 402, exhausted, 3, false, false, "AAB"},
		{"no attempts left", 429, exhausted, 1, false, false, "AA"},
		{"ordinary limit", 429, `{"code":6004}`, 3, false, false, "AA"},
		{"ambiguous", 429, `{"msg":"额度已用尽"}`, 3, false, false, "AA"},
		{"gateway quoted error", 503, exhausted, 3, false, false, "AA"},
		{"billed", 429, `{"code":14018,"usage":{"credit":0}}`, 3, false, false, "AA"},
		{"nested bill", 429, `{"error":{"data":{"code":14018,"usage":{"credit":1}}}}`, 3, false, false, "AA"},
		{"replacement refused", 429, exhausted, 3, false, true, "AAB"},
		{"two exhausted", 429, exhausted, 3, false, false, "AABC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := routingPool()
			p.SetMaxInFlight(1)
			p.Add(&auth.Auth{UID: "C", AccessToken: "at-C", ExpiresAt: 9999999999})
			p.SetCredits("C", 1000)
			sess := routingSession(p)
			key := testScopedChatKey("c", "glm-5.2")
			sess.Bind(key, "A")
			calls := ""
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				calls += strings.TrimPrefix(authz, "Bearer at-")
				switch len(calls) {
				case 1:
					return 200, strings.ReplaceAll(routingSSE, "10000", "61402"), true
				case 2:
					return tc.status, tc.body, false
				case 3:
					if tc.want == "AABC" {
						return 429, exhausted, false
					}
					if tc.failNext {
						return 429, `{"code":6004}`, false
					}
				}
				return 200, routingSSE, true
			})
			h := newTestHandler(t, Config{Pool: p, Session: sess, Upstream: up, MaxRotate: tc.maxAttempts})
			send := func() int {
				rec := httptest.NewRecorder()
				body := routingBody
				if tc.stream {
					body = strings.Replace(body, "{", `{"stream":true,`, 1)
				}
				h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
				return rec.Code
			}
			if send() != 200 {
				t.Fatal("warmup failed")
			}
			status := send()
			if calls != tc.want {
				t.Fatalf("calls=%q want=%q status=%d", calls, tc.want, status)
			}
			wantUID := "A"
			if len(tc.want) > 2 && !tc.failNext {
				wantUID = tc.want[len(tc.want)-1:]
				if status != 200 || p.HealthyForModel("A", "glm-5.2") {
					t.Fatalf("replacement status=%d or original account still healthy", status)
				}
			} else if status == 200 {
				t.Fatal("unexpected success")
			}
			if l, ok := sess.LookupLease(key); !ok || l.UID != wantUID {
				t.Fatalf("binding=%+v want %q", l, wantUID)
			}
			if wantUID != "A" && (send() != 200 || calls != tc.want+wantUID) {
				t.Fatalf("next turn did not follow the replacement: %q", calls)
			}
			checkAdmissionReleased(t, p)
		})
	}
}

func TestCachePinCreditWhileQueued(t *testing.T) {
	for _, shared := range []bool{false, true} {
		for _, confirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("shared=%t/confirmed=%t", shared, confirmed), func(t *testing.T) {
				const a, b = "cold-00", "cold-01"
				f := newColdAdmissionFixture(t, shared)
				p := f.pools[0]
				allow := map[string]bool{a: true, b: true}
				doc := coldAdmissionDoc("confirmed exhaustion")
				h := f.handlers[0]
				seed := coldAdmissionBegin(h, "queued", doc, allow)
				h.cfg.Session.Bind(seed.key, a)
				h.cacheRouter.Observe(a, seed.trace, 111112, 111112, 0, true, 0, time.Second)
				h.cacheRouter.Observe(b, seed.trace, 32000, 32000, 0, true, 0, time.Second)
				begin := func() *chatRoute { return coldAdmissionBegin(h, "queued", doc, allow) }
				held := coldAdmissionWave(t, []*chatRoute{begin(), begin(), begin()}, allow)
				for _, r := range held {
					if r.uid != a {
						t.Fatal("failed to occupy primary", r.err)
					}
				}
				c := begin()
				deadline := c.pinDeadline()
				done := make(chan coldAdmissionResult, 1)
				go func() {
					got, err := c.acquire(t.Context(), nil, allow)
					res := coldAdmissionResult{route: c, err: err}
					if got != nil {
						res.uid = got.UID
					}
					done <- res
				}()
				awaitRouteQueue(t, p, a, 1)
				if confirmed {
					f.pools[1].ConfirmCreditExhaustion(a)
				}
				// A late keyword-only error must neither create nor erase evidence.
				f.pools[1].CooldownUntilTomorrow4AM(a, "余额不足")
				ok, err := p.ConfirmedExhaustionContext(t.Context(), a, c.model, nil)
				if err != nil || ok != confirmed {
					t.Fatal("ambiguous cooldown changed credit evidence", err)
				}
				coldAdmissionRelease(t, held)
				r := <-done
				want := ""
				if confirmed {
					want = b
				}
				if r.err != nil || r.uid != want || c.pinDeadline() != deadline {
					t.Fatalf("got=%q want=%q err=%v deadline changed=%v", r.uid, want, r.err, c.pinDeadline() != deadline)
				}
				if confirmed {
					if c.pinnedUID != b || c.lease.UID != a {
						t.Fatal("replacement not pinned or binding changed before success")
					}
					coldAdmissionRelease(t, []coldAdmissionResult{r})
					now := time.Now()
					c.success(&chatStat{uid: b, start: now}, now, false)
					if l, ok := f.handlers[1].cfg.Session.LookupLease(c.key); !ok || l.UID != b {
						t.Fatal("successful replacement not visible to other member")
					}
				}
				checkAdmissionReleased(t, p)
			})
		}
	}
}

func TestCachePinCreditAdmissionGuards(t *testing.T) {
	p := routingPool()
	c := pinnedRouteWithBudget(t, p, 32000, 0, 0, 0)
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req = req.WithContext(context.WithValue(req.Context(), scopeKey{}, requestScope{kind: "admin", adminKey: true}))
	acct, err := c.acquire(t.Context(), nil, nil)
	if err != nil || acct == nil || acct.UID != "A" {
		t.Fatal("failed to acquire A", err)
	}
	p.ConfirmCreditExhaustion("A")
	if err := c.authorize(req, acct); !errors.Is(err, errPinExhausted) {
		t.Fatalf("expected confirmed pre-send refusal, got %v", err)
	}
	if err := c.release("A"); err != nil {
		t.Fatal(err)
	}
	c.exhaustedPin = "A"
	tried := map[string]bool{"A": true}
	if a, err := c.acquire(t.Context(), tried, map[string]bool{"A": true}); err != nil || a != nil {
		t.Fatal("scope widened on retry", err)
	}
	c.started = time.Now().Add(-16 * time.Second)
	if a, err := c.acquire(t.Context(), tried, nil); err != nil || a != nil {
		t.Fatal("budget reset on retry", err)
	}
	p.Enable("A")
	if ok, err := p.ConfirmedExhaustionContext(t.Context(), "A", c.model, nil); ok || err != nil {
		t.Fatal("stale confirmation after recovery", err)
	}
	checkAdmissionReleased(t, p)
}

func TestCachePinCreditBeforeSend(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			p := routingPool()
			sess := routingSession(p)
			sess.Bind(testScopedChatKey("c", "glm-5.2"), "A")
			calls := ""
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				calls += strings.TrimPrefix(authz, "Bearer at-")
				return 200, strings.ReplaceAll(routingSSE, "10000", "32000"), true
			})
			dials := 0
			up.DialProxy = func(string, string) (*url.URL, error) {
				dials++
				if dials == 2 {
					p.ConfirmCreditExhaustion("A")
				}
				return nil, nil
			}
			h := newTestHandler(t, Config{Pool: p, Session: sess, Upstream: up, MaxRotate: limit})
			serve := func() int {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(routingBody)))
				return rec.Code
			}
			if serve() != 200 {
				t.Fatal("warmup")
			}
			status := serve()
			if limit == 1 && (status != 503 || calls != "A") || limit == 2 && (status != 200 || calls != "AB") {
				t.Fatalf("status=%d calls=%s preflights=%d", status, calls, dials)
			}
			checkAdmissionReleased(t, p)
		})
	}
}

func TestCachePinCreditBusySmallReplacement(t *testing.T) {
	p := routingPool()
	p.SetMaxInFlight(1)
	p.Add(&auth.Auth{UID: "C"})
	p.SetCredits("C", 1000)
	c := pinnedRouteWithBudget(t, p, 32000, 1000, 300*time.Millisecond, 3*time.Second)
	p.ConfirmCreditExhaustion("A")
	c.exhaustedPin = "A"
	if !p.Acquire("B") {
		t.Fatal("hold B")
	}
	acct, err := c.acquire(t.Context(), map[string]bool{"A": true}, nil)
	p.Release("B")
	if err != nil || acct == nil || acct.UID != "C" || c.pinnedUID != "C" || c.wait > time.Second {
		t.Fatalf("busy small replacement blocked C, pin=%q wait=%v err=%v", c.pinnedUID, c.wait, err)
	}
	if err := c.release("C"); err != nil {
		t.Fatal(err)
	}
	checkAdmissionReleased(t, p)
}

func TestCachePinCreditColdShared(t *testing.T) {
	const a, b = "cold-00", "cold-01"
	f := newColdAdmissionFixture(t, true)
	allow := map[string]bool{a: true, b: true}
	doc := coldAdmissionDoc("cold credit replacement")
	h := f.handlers[0]
	seed := coldAdmissionBegin(h, "shared-cold", doc, allow)
	h.cfg.Session.Bind(seed.key, a)
	h.cacheRouter.Observe(a, seed.trace, 61402, 61402, 0, true, 0, time.Second)
	first := coldAdmissionBegin(h, "shared-cold", doc, allow)
	second := coldAdmissionBegin(h, "shared-cold", doc, allow)
	f.pools[1].ConfirmCreditExhaustion(a)
	first.exhaustedPin, second.exhaustedPin = a, a
	results := coldAdmissionWave(t, []*chatRoute{first}, allow)
	if got := results[0]; got.uid != b || got.err != nil || first.pinnedUID != b {
		t.Fatal("cold replacement was not reserved", got.uid, got.err)
	}
	coldAdmissionRelease(t, results)
	f.pools[1].Cooldown(b, pool.CoolSoft, time.Minute, "temporarily unavailable")
	if acct, err := second.acquire(t.Context(), nil, allow); err != nil || acct != nil {
		t.Fatal("replacement escaped scope or used a cooling account", err)
	}
	f.assertIdle(t)
}

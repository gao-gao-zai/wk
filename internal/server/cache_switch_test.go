package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
)

func TestCacheRouteSwitchesPrimaryAfterSuccess(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "local"
		if shared {
			name = "postgres-two-members"
		}
		t.Run(name, func(t *testing.T) {
			const (
				primary = "cold-00"
				winner  = "cold-01"
				late    = "cold-02"
			)
			f := newColdAdmissionFixture(t, shared)
			doc := coldAdmissionDoc("synthetic primary switch")
			begin := func(member int, allow map[string]bool) *chatRoute {
				return coldAdmissionBegin(f.handlers[member], "primary-switch", doc, allow)
			}
			acquire := func(route *chatRoute, allow map[string]bool, want string) []coldAdmissionResult {
				results := coldAdmissionWave(t, []*chatRoute{route}, allow)
				if got := results[0]; got.err != nil || got.uid != want {
					t.Fatalf("acquire %q: got %q, err=%v", want, got.uid, got.err)
				}
				return results
			}
			complete := func(route *chatRoute, uid string) {
				sent := time.Now()
				route.success(&chatStat{uid: uid, start: sent}, sent, false)
			}

			onlyPrimary := map[string]bool{primary: true}
			seed := begin(0, onlyPrimary)
			first := acquire(seed, onlyPrimary, primary)
			original := seed.lease
			if original.UID != primary || original.Version == 0 {
				t.Fatalf("invalid initial binding: %+v", original)
			}
			second := acquire(begin(0, onlyPrimary), onlyPrimary, primary)
			third := acquire(begin(1, onlyPrimary), onlyPrimary, primary)

			// Both alternatives acquire while A is healthy but full. Keep both
			// requests active until their success callbacks can run in reverse order.
			allowLate := map[string]bool{primary: true, late: true}
			stale := begin(1, allowLate)
			staleResult := acquire(stale, allowLate, late)
			allowWinner := map[string]bool{primary: true, winner: true}
			switching := begin(0, allowWinner)
			winnerResult := acquire(switching, allowWinner, winner)
			current, ok := f.handlers[1].cfg.Session.LookupLease(seed.key)
			if !ok || current != original || stale.lease != original || switching.lease != original {
				t.Fatalf("binding changed before success: got %+v, want %+v", current, original)
			}

			complete(switching, winner)
			promoted, ok := f.handlers[1].cfg.Session.LookupLease(seed.key)
			if !ok || promoted.UID != winner || promoted.Version == original.Version {
				t.Fatalf("successful switch did not publish a new binding: %+v", promoted)
			}
			complete(stale, late)
			current, ok = f.handlers[0].cfg.Session.LookupLease(seed.key)
			if !ok || current != promoted {
				t.Fatalf("late completion replaced the newer binding: got %+v, want %+v", current, promoted)
			}

			for _, results := range [][]coldAdmissionResult{first, second, third, winnerResult, staleResult} {
				coldAdmissionRelease(t, results)
			}
			next := begin(1, nil)
			if next.lease != promoted {
				t.Fatalf("next request resolved %+v, want %+v", next.lease, promoted)
			}
			coldAdmissionRelease(t, acquire(next, nil, winner))
			f.assertIdle(t)
		})
	}
}

func TestChatStickySwitchStreamCompletion(t *testing.T) {
	const errorFrame = "data: {\"error\":{\"message\":\"synthetic failure\"}}\n\ndata: [DONE]\n\n"
	partial := strings.Split(sseOK, "data: [DONE]")[0]
	for _, tc := range []struct {
		name, wire, want string
		raw              bool
	}{
		{"normalized", sseOK, "B", false},
		{"raw", sseOK, "B", true},
		{"normalized synthesized end", partial, "A", false},
		{"raw missing end", partial, "A", true},
		{"raw upstream error", partial + errorFrame, "A", true},
		{"raw error with numeric id", partial + strings.Replace(errorFrame, "{", `{"id":123,`, 1), "A", true},
		{"raw empty response", "data: [DONE]\n\n", "A", true},
		{"normalized upstream error", partial + errorFrame, "A", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := routingPool()
			p.SetMaxInFlight(1)
			p.Acquire("A")
			defer p.Release("A")
			sess := routingSession(p)
			key := testScopedChatKey("c", "glm-5.2")
			sess.Bind(key, "A")
			before, _ := sess.LookupLease(key)
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				if authz != "Bearer at-B" {
					t.Error("unexpected upstream account")
				}
				return 200, tc.wire, true
			})
			h := newTestHandler(t, Config{Pool: p, Upstream: up, Session: sess, Passthrough: tc.raw,
				CacheRouting: cacheroute.Config{WaitTimeout: 20 * time.Millisecond, MaxCacheLoss: .1}})
			body := strings.Replace(routingBody, "{", `{"stream":true,`, 1)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
			if rec.Code != 200 || rec.Body.Len() == 0 {
				t.Fatalf("missing stream: status %d", rec.Code)
			}
			after, ok := sess.LookupLease(key)
			if !ok || after.UID != tc.want || (tc.want == "A" && after != before) {
				t.Fatalf("got %+v, want %q (before %+v)", after, tc.want, before)
			}
		})
	}
}

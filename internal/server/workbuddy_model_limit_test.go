package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

type recordedModelLimit struct {
	uid, model          string
	observedAt, resetAt int64
}

type modelLimitTestMetrics struct {
	limits []recordedModelLimit
}

func (*modelLimitTestMetrics) AddMetrics(_, _, _, _, _, _, _, _, _, _, _, _, _ int64) error {
	return nil
}

func (*modelLimitTestMetrics) SnapshotMetrics() map[string]any { return nil }

func (s *modelLimitTestMetrics) RecordModelLimit(uid, model string, observedAt, resetAt int64) error {
	s.limits = append(s.limits, recordedModelLimit{uid, model, observedAt, resetAt})
	return nil
}

func modelLimitChatRequest(h http.Handler, stream bool) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"model":"kimi-k3-1","messages":[{"role":"user","content":"fixture"}],"stream":%t}`, stream)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return w
}

func TestWorkBuddyModelLimitRecordsAttemptBeforeSuccessfulRotation(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).In(time.FixedZone("UTC+8", 8*3600)).Truncate(time.Second)
	denial := fmt.Sprintf(`{"code":6004,"msg":"将在 %s UTC+8 重置"}`, reset.Format("2006-01-02 15:04:05"))
	var calls []string
	up := newFakeUpstream(t, func(token string) (int, string, bool) {
		calls = append(calls, token)
		if len(calls) == 1 {
			return http.StatusTooManyRequests, denial, false
		}
		return http.StatusOK, sseOK, true
	})
	p := testPoolWith(
		&auth.Auth{UID: "first", AccessToken: "first", ExpiresAt: 9999999999},
		&auth.Auth{UID: "second", AccessToken: "second", ExpiresAt: 9999999999},
	)
	metrics := new(modelLimitTestMetrics)
	h := newTestHandler(t, Config{Pool: p, Upstream: up, MaxRotate: 2, MetricsStore: metrics})
	before := time.Now().Unix()
	w := modelLimitChatRequest(h, false)
	if w.Code != http.StatusOK || len(calls) != 2 || calls[0] == calls[1] {
		t.Fatalf("expected successful account rotation, status=%d calls=%v body=%s", w.Code, calls, w.Body)
	}
	if len(metrics.limits) != 1 {
		t.Fatalf("recorded limits = %v", metrics.limits)
	}
	event := metrics.limits[0]
	if event.uid != strings.TrimPrefix(calls[0], "Bearer ") || event.model != "kimi-k3-1" || event.resetAt != reset.Unix() || event.observedAt < before || event.observedAt > time.Now().Unix() {
		t.Fatalf("unexpected event %+v", event)
	}
}

func TestWorkBuddyModelLimitRecordsObservedEnvelopes(t *testing.T) {
	const nested = `{"error":{"code":"6004","message":"rate limited"}}`
	const normal = `{"choices":[{"index":0,"delta":{"content":"6004", "tool_calls":[{"index":0,"function":{"code":6004}}]}}]}`
	for _, tc := range []struct {
		name, body string
		status     int
		sse        bool
		want       int
	}{
		{"wrapped HTTP error", "upstream soft_rate: " + nested, http.StatusServiceUnavailable, false, 1},
		{"generic HTTP 429", `{"message":"rate limit", "other":6004}`, http.StatusTooManyRequests, false, 0},
		{"multiline JSON", "\n{\n  \"response\":" + nested + "\n}", http.StatusOK, false, 1},
		{"first SSE frame", "data: " + nested + "\n\n", http.StatusOK, true, 1},
		{"later SSE frame", "data: " + normal + "\n\ndata: " + nested, http.StatusOK, true, 1},
		{"ordinary SSE output", "data: " + normal + "\n\ndata: [DONE]\n\n", http.StatusOK, true, 0},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				calls := 0
				up := newFakeUpstream(t, func(string) (int, string, bool) {
					calls++
					return tc.status, tc.body, tc.sse
				})
				p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
				metrics := new(modelLimitTestMetrics)
				h := newTestHandler(t, Config{Pool: p, Upstream: up, MaxRotate: 1, MetricsStore: metrics})
				modelLimitChatRequest(h, stream)
				if calls != 1 || len(metrics.limits) != tc.want {
					t.Fatalf("calls=%d limits=%v", calls, metrics.limits)
				}
				if tc.want != 0 && metrics.limits[0].resetAt != 0 {
					t.Fatalf("no reset was supplied: %+v", metrics.limits[0])
				}
			})
		}
	}
}

func TestWorkBuddyModelLimitPreservesDistinctFramesInOneRead(t *testing.T) {
	metrics := new(modelLimitTestMetrics)
	wire := "data: {\"code\":6004}\n\ndata: {\"code\":6004}\n\n"
	stats := newChatStatsReaderSince(strings.NewReader(wire), time.Now())
	stats.modelLimit = workBuddyModelLimitObservation{store: metrics, uid: "u1", model: "kimi-k3"}
	if _, err := stats.Read(make([]byte, len(wire))); err != nil {
		t.Fatal(err)
	}
	if len(metrics.limits) != 2 {
		t.Fatalf("recorded limits = %v", metrics.limits)
	}
}

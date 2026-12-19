package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
)

type anthropicAffinityWriter struct {
	*httptest.ResponseRecorder
	beforeWrite func([]byte) error
	beforeFlush func() error
}

func (w *anthropicAffinityWriter) Write(body []byte) (int, error) {
	if err := w.beforeWrite(body); err != nil {
		return 0, err
	}
	return w.ResponseRecorder.Write(body)
}

func (w *anthropicAffinityWriter) FlushError() error {
	if err := w.beforeFlush(); err != nil {
		return err
	}
	w.Flush()
	return nil
}

func TestAnthropicStickySwitchCompletion(t *testing.T) {
	const toolArray = `data: {"id":"chat-tool","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"[]"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	const conflictingIDs = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"lookup","arguments":"{"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	noFinish := strings.SplitN(sseOK, "\n\n", 2)[0] + "\n\ndata: [DONE]\n\n"
	noSentinel := strings.SplitN(sseOK, "data: [DONE]", 2)[0]
	toolStop := strings.Replace(sseOK, `"finish_reason":"stop"`, `"finish_reason":"tool_calls"`, 1)
	functionStop := strings.Replace(sseOK, `"finish_reason":"stop"`, `"finish_reason":"function_call"`, 1)
	for _, tc := range []struct {
		name, wire, wantUID, wantBody, failWrite   string
		stream, failFlush, disableCapture, noFlush bool
		missingTools                               bool
		status, wantJSONFlushes                    int
	}{
		{name: "conflicting IDs in aggregate", wire: conflictingIDs, wantUID: "A", wantBody: `"type":"error"`, status: http.StatusBadGateway},
		{name: "conflicting IDs in stream", wire: conflictingIDs, wantUID: "A", wantBody: "event: error", stream: true, status: http.StatusOK},
		{name: "aggregate success", wire: sseOK, wantUID: "B", wantBody: `"type":"message"`, status: http.StatusOK, wantJSONFlushes: 1},
		{name: "aggregate success without capture", wire: sseOK, wantUID: "B", wantBody: `"type":"message"`, status: http.StatusOK, disableCapture: true, wantJSONFlushes: 1},
		{name: "aggregate success on writer without flush", wire: sseOK, wantUID: "B", wantBody: `"type":"message"`, status: http.StatusOK, noFlush: true},
		{name: "aggregate flush failed", wire: sseOK, wantUID: "A", wantBody: `"type":"message"`, status: http.StatusOK, failFlush: true, wantJSONFlushes: 1},
		{name: "aggregate flush failed without capture", wire: sseOK, wantUID: "A", wantBody: `"type":"message"`, status: http.StatusOK, failFlush: true, disableCapture: true, wantJSONFlushes: 1},
		{name: "aggregate conversion rejected", wire: toolArray, wantUID: "A", wantBody: `"type":"error"`, status: http.StatusBadGateway},
		{name: "aggregate write failed", wire: sseOK, wantUID: "A", failWrite: `"type":"message"`, status: http.StatusOK},
		{name: "aggregate tool stop without tool call", wire: toolStop, wantUID: "A", wantBody: `"type":"api_error"`, status: http.StatusBadGateway, missingTools: true},
		{name: "aggregate function stop without tool call", wire: functionStop, wantUID: "A", wantBody: `"type":"api_error"`, status: http.StatusBadGateway, missingTools: true},
		{name: "stream success", wire: sseOK, wantUID: "B", wantBody: "event: message_stop", stream: true, status: http.StatusOK},
		{name: "stream tool stop without tool call", wire: toolStop, wantUID: "A", wantBody: "event: error", stream: true, status: http.StatusOK, missingTools: true},
		{name: "stream function stop without tool call", wire: functionStop, wantUID: "A", wantBody: "event: error", stream: true, status: http.StatusOK, missingTools: true},
		{name: "stream missing finish", wire: noFinish, wantUID: "A", wantBody: "event: error", stream: true, status: http.StatusOK},
		{name: "stream missing sentinel", wire: noSentinel, wantUID: "A", wantBody: "event: message_stop", stream: true, status: http.StatusOK},
		{name: "stream invalid tool arguments", wire: toolArray, wantUID: "A", wantBody: "event: error", stream: true, status: http.StatusOK},
		{name: "stream flush failed without capture", wire: sseOK, wantUID: "A", wantBody: "event: message_stop", stream: true, failFlush: true, disableCapture: true, status: http.StatusOK},
		{name: "stream terminal flush failed", wire: sseOK, wantUID: "A", wantBody: "event: message_stop", stream: true, failFlush: true, status: http.StatusOK},
		{name: "stream terminal write failed", wire: sseOK, wantUID: "A", failWrite: "event: message_stop", stream: true, status: http.StatusOK},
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
			sends := 0
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				sends++
				if authz != "Bearer at-B" {
					t.Error("unexpected upstream account")
				}
				return http.StatusOK, tc.wire, true
			})
			h := newTestHandler(t, Config{AnthropicAPI: true, Pool: p, Upstream: up, Session: sess,
				CacheRouting: cacheroute.Config{WaitTimeout: 20 * time.Millisecond, MaxCacheLoss: .1}})
			t.Cleanup(h.requestCapture.clear)
			if tc.disableCapture {
				h.requestCapture.initLocked()
				h.requestCapture.enabled = false
			}
			body := strings.Replace(routingBody, "{", `{"max_tokens":100,`, 1)
			if tc.stream {
				body = strings.Replace(body, "{", `{"stream":true,`, 1)
			}
			checkBinding := func(step string) {
				if lease, ok := sess.LookupLease(key); !ok || lease != before {
					t.Errorf("binding changed before %s: got %+v, want %+v", step, lease, before)
				}
			}
			failedWrite, failedFlush := false, false
			jsonFlushes := 0
			rec := &anthropicAffinityWriter{ResponseRecorder: httptest.NewRecorder()}
			rec.beforeWrite = func(chunk []byte) error {
				checkBinding("response write")
				if tc.failWrite != "" && strings.Contains(string(chunk), tc.failWrite) {
					failedWrite = true
					return errors.New("synthetic client write failure")
				}
				return nil
			}
			rec.beforeFlush = func() error {
				checkBinding("response flush")
				if tc.stream {
					if !strings.Contains(rec.Body.String(), "event: message_stop") {
						return nil
					}
				} else {
					jsonFlushes++
					if !json.Valid(rec.Body.Bytes()) {
						t.Error("flush ran before the complete JSON response was written")
					}
				}
				if tc.failFlush {
					failedFlush = true
					return errors.New("synthetic terminal flush failure")
				}
				return nil
			}
			var writer http.ResponseWriter = rec
			if tc.noFlush {
				writer = struct{ http.ResponseWriter }{rec}
			}
			h.ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.wantBody) || failedWrite != (tc.failWrite != "") {
				t.Fatalf("unexpected response: status=%d, injected write failure=%t, body=%s", rec.Code, failedWrite, rec.Body)
			}
			if jsonFlushes != tc.wantJSONFlushes || failedFlush != tc.failFlush {
				t.Fatalf("unexpected flush: JSON flushes=%d, failure injected=%t", jsonFlushes, failedFlush)
			}
			if tc.wire == conflictingIDs && (strings.Contains(rec.Body.String(), `"type":"tool_use"`) || strings.Contains(rec.Body.String(), "event: message_stop")) {
				t.Fatalf("conflict became success: %s", rec.Body)
			}
			if tc.missingTools {
				response := rec.Body.String()
				if !strings.Contains(response, "has no tool calls") || strings.Contains(response, "event: message_stop") || strings.Contains(response, `"stop_reason":"tool_use"`) {
					t.Fatalf("unexpected completion for tool stop without tool call: %s", response)
				}
			}
			if (tc.failFlush || tc.missingTools) && h.inferenceResults.snapshot()["output"]["failed"] != 1 {
				t.Fatal("expected failed output observation")
			}
			after, ok := sess.LookupLease(key)
			if !ok || after.UID != tc.wantUID || (tc.wantUID == "A" && after != before) || (tc.wantUID == "B" && after.Version == before.Version) {
				t.Fatalf("got %+v, want %q (before %+v)", after, tc.wantUID, before)
			}
			if sends != 1 {
				t.Fatalf("got %d upstream sends, want 1", sends)
			}
			for _, state := range p.RoutingStates("glm-5.2", nil) {
				if state.UID == "B" && state.InFlight != 0 {
					t.Fatalf("backup account still holds %d in-flight leases", state.InFlight)
				}
			}
		})
	}
}

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

type responseOrderEvent struct {
	name string
	data map[string]any
}

func responseOrderEvents(t *testing.T, body string) []responseOrderEvent {
	t.Helper()
	var events []responseOrderEvent
	for _, frame := range strings.Split(body, "\n\n") {
		var name, payload string
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "event: ") {
				name = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				payload = strings.TrimPrefix(line, "data: ")
			}
		}
		if name == "" || payload == "" || payload == "[DONE]" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(payload), &data); err != nil {
			t.Fatal(err)
		}
		events = append(events, responseOrderEvent{name: name, data: data})
	}
	return events
}

func responseOrderStream(t *testing.T, order []string) string {
	t.Helper()
	var body strings.Builder
	for _, kind := range order {
		var delta map[string]any
		switch kind {
		case "reasoning":
			delta = map[string]any{"reasoning_content": "synthetic thought"}
		case "message":
			delta = map[string]any{"content": "synthetic answer"}
		default:
			index := 7
			if kind == "call-low" {
				index = 1
			}
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": index, "id": kind, "type": "function", "function": map[string]any{"name": "lookup", "arguments": fmt.Sprintf(`{"slot":%d}`, index)}}}}
		}
		chunk := map[string]any{"id": "chatcmpl-order", "model": "glm-5.2", "choices": []any{map[string]any{"index": 0, "delta": delta}}}
		raw, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&body, "data: %s\n\n", raw)
	}
	body.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":5,\"total_tokens\":8}}\n\ndata: [DONE]\n\n")
	return body.String()
}

func TestResponsesToolDoneFollowsAllocatedOutputIndex(t *testing.T) {
	orders := [][]string{
		{"reasoning", "message", "call-high", "call-low"},
		{"call-high", "call-low", "message", "reasoning"},
		{"message", "call-high", "reasoning", "call-low"},
	}
	for _, order := range orders {
		for _, historyFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/historyFails=%v", strings.Join(order, "-"), historyFails), func(t *testing.T) {
				rec := httptest.NewRecorder()
				callbackCount := 0
				w := &responsesStreamWriter{header: make(http.Header), dst: rec}
				w.onComplete = func(id string, assistant map[string]any) error {
					callbackCount++
					if id != "chatcmpl-order" || assistant["content"] != "synthetic answer" || assistant["reasoning_content"] != "synthetic thought" {
						t.Fatalf("unexpected saved assistant: id=%s assistant=%v", id, assistant)
					}
					calls := assistant["tool_calls"].([]any)
					if len(calls) != 2 || calls[0].(map[string]any)["id"] != "call-low" || calls[1].(map[string]any)["id"] != "call-high" {
						t.Fatalf("history tool ordering changed: %v", calls)
					}
					if strings.Contains(rec.Body.String(), "event: response.output_item.done") {
						t.Fatal("tool item became executable before history callback")
					}
					if historyFails {
						return errors.New("synthetic storage failure detail")
					}
					return nil
				}
				stream := responseOrderStream(t, order)
				if n, err := w.Write([]byte(stream)); err != nil || n != len(stream) {
					t.Fatalf("Write: n=%d err=%v", n, err)
				}
				if err := w.complete(); err != nil || callbackCount != 1 {
					t.Fatalf("completion: err=%v callbacks=%d", err, callbackCount)
				}
				var added, done []any
				var completed map[string]any
				lastDoneIndex := -1
				for _, event := range responseOrderEvents(t, rec.Body.String()) {
					if strings.HasSuffix(event.name, ".done") {
						index := int(event.data["output_index"].(float64))
						if index < lastDoneIndex {
							t.Fatalf("done lifecycle moved backwards: %d after %d", index, lastDoneIndex)
						}
						lastDoneIndex = index
					}
					switch event.name {
					case "response.output_item.added":
						added = append(added, event.data["item"])
					case "response.output_item.done":
						if event.data["output_index"] != float64(len(done)) {
							t.Fatalf("unexpected done index: %v", event.data)
						}
						done = append(done, event.data["item"])
					case "response.completed":
						completed = event.data["response"].(map[string]any)
					}
				}
				if len(added) != len(order) || len(done) != len(order) || completed == nil {
					t.Fatalf("missing output: added=%d done=%d completed=%v", len(added), len(done), completed != nil)
				}
				for index := range done {
					a, d := added[index].(map[string]any), done[index].(map[string]any)
					if a["id"] != d["id"] || a["type"] != d["type"] {
						t.Fatalf("slot %d changed identity: %v -> %v", index, a, d)
					}
				}
				if !reflect.DeepEqual(done, completed["output"]) || completed["usage"].(map[string]any)["total_tokens"] != float64(8) {
					t.Fatalf("completed response differs from done items or usage: %v", completed)
				}
				if historyFails {
					if completed["history_stored"] != false || completed["history_error"].(map[string]any)["code"] != "response_history_unavailable" {
						t.Fatalf("history failure not reported: %v", completed)
					}
					if strings.Contains(rec.Body.String(), "synthetic storage failure detail") {
						t.Fatal("raw history error exposed")
					}
				} else if _, exists := completed["history_error"]; exists {
					t.Fatal("successful history callback reported failure")
				}
			})
		}
	}
}

func TestResponsesToolDoneReplayStaysPairedOverHTTP(t *testing.T) {
	orders := [][]string{
		{"call-high", "reasoning", "message", "call-low"},
		{"call-high", "call-low", "reasoning", "message"},
		{"reasoning", "message", "call-high", "call-low"},
		{"message", "call-high", "reasoning", "call-low"},
	}
	for _, order := range orders {
		t.Run(strings.Join(order, "-"), func(t *testing.T) {
			var mu sync.Mutex
			var requests []map[string]any
			up := newFakeUpstream(t, func(string) (int, string, bool) { return http.StatusOK, sseOK, true })
			up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				var doc map[string]any
				if err := json.Unmarshal(raw, &doc); err != nil {
					return nil, err
				}
				mu.Lock()
				requests = append(requests, doc)
				count := len(requests)
				mu.Unlock()
				body := sseOK
				if count == 1 {
					// Interleaved calls and assistant fragments still belong to one
					// pending batch before the first tool result is received.
					body = responseOrderStream(t, order)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			h := newTestHandler(t, Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "synthetic-token", ExpiresAt: 9999999999}), Upstream: up})
			first := doResponsesRequest(h, `{"model":"glm-5.2","input":"synthetic opening","stream":true,"store":false}`)
			if first.Code != http.StatusOK {
				t.Fatalf("first response: code=%d body=%s", first.Code, first.Body)
			}
			input := []any{map[string]any{"role": "user", "content": "synthetic opening"}}
			for _, event := range responseOrderEvents(t, first.Body.String()) {
				if event.name == "response.output_item.done" {
					input = append(input, event.data["item"])
				}
			}
			input = append(input,
				map[string]any{"type": "function_call_output", "call_id": "call-high", "output": "synthetic result high"},
				map[string]any{"type": "function_call_output", "call_id": "call-low", "output": "synthetic result low"},
				map[string]any{"role": "user", "content": "continue"},
			)
			body := mustResponseOrderJSON(t, map[string]any{"model": "glm-5.2", "input": input, "stream": true, "store": false})
			second := doResponsesRequest(h, string(body))
			if second.Code != http.StatusOK {
				t.Fatalf("replay response: code=%d body=%s", second.Code, second.Body)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(requests) != 2 {
				t.Fatalf("upstream requests=%d want 2", len(requests))
			}
			messages := requests[1]["messages"].([]any)
			toolHeads := 0
			var reasoning, text strings.Builder
			for index, raw := range messages {
				message := raw.(map[string]any)
				if message["role"] == "assistant" {
					if value, ok := message["reasoning_content"].(string); ok {
						reasoning.WriteString(value)
					}
					if parts, ok := message["content"].([]any); ok {
						for _, part := range parts {
							text.WriteString(part.(map[string]any)["text"].(string))
						}
					} else if value, ok := message["content"].(string); ok && value != "" {
						t.Fatal("structured assistant content was flattened")
					}
				}
				calls, _ := message["tool_calls"].([]any)
				if len(calls) == 0 {
					continue
				}
				toolHeads++
				if len(calls) != 2 || index+2 >= len(messages) {
					t.Fatalf("incomplete parallel call head: %v", message)
				}
				ids := map[string]bool{}
				for _, call := range calls {
					ids[call.(map[string]any)["id"].(string)] = true
				}
				if len(ids) != 2 || !ids["call-high"] || !ids["call-low"] {
					t.Fatalf("parallel call IDs changed: %v", calls)
				}
				for offset, id := range []string{"call-high", "call-low"} {
					result := messages[index+1+offset].(map[string]any)
					if result["role"] != "tool" || result["tool_call_id"] != id {
						t.Fatalf("parallel results are not adjacent in original result order: %v", messages)
					}
				}
			}
			if toolHeads != 1 || reasoning.String() != "synthetic thought" || text.String() != "synthetic answer" {
				t.Fatalf("replay lost or duplicated assistant output: heads=%d reasoning=%q text=%q", toolHeads, reasoning.String(), text.String())
			}
		})
	}
}

func TestResponsesStructuredContentAndAssistantMetadataPreserved(t *testing.T) {
	parts := []any{
		map[string]any{"type": "text", "text": "synthetic", "annotations": []any{map[string]any{"kind": "synthetic"}}},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA==", "detail": "high"}, "extra": "keep-image"},
		map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "AA==", "format": "wav"}, "extra": "keep-audio", "format": "extra-format"},
		map[string]any{"type": "file", "file": map[string]any{"file_id": "synthetic-file"}, "extra": "keep-file", "filename": "extra-name"},
	}
	before, _ := json.Marshal(parts)
	converted := responseContentToChat(parts)
	if !reflect.DeepEqual(converted, parts) {
		t.Fatalf("Chat-shaped content changed: %v", converted)
	}
	converted[0].(map[string]any)["text"] = "modified result only"
	after, _ := json.Marshal(parts)
	if string(before) != string(after) {
		t.Fatal("conversion mutated input parts")
	}
	var messages []map[string]any
	if err := appendResponseInput(&messages, []any{map[string]any{"type": "message", "role": "assistant", "name": "synthetic-agent", "phase": "analysis", "refusal": "synthetic refusal", "reasoning_content": "first thought", "reasoning": "second thought", "content": parts, "id": "response-only-id", "status": "completed"}}); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages=%d", len(messages))
	}
	for key, want := range map[string]any{"name": "synthetic-agent", "phase": "analysis", "refusal": "synthetic refusal", "reasoning_content": "first thought", "reasoning": "second thought"} {
		if messages[0][key] != want {
			t.Errorf("metadata %s lost", key)
		}
	}
	if !reflect.DeepEqual(messages[0]["content"], parts) || messages[0]["id"] != nil || messages[0]["status"] != nil || messages[0]["type"] != nil {
		t.Fatalf("content changed or Responses item fields leaked: %v", messages[0])
	}
	responsePart := map[string]any{"type": "output_text", "text": "synthetic answer", "annotations": []any{map[string]any{"kind": "synthetic"}}}
	got := responseContentToChat([]any{responsePart})[0].(map[string]any)
	if got["type"] != "text" || !reflect.DeepEqual(got["annotations"], responsePart["annotations"]) || responsePart["type"] != "output_text" {
		t.Fatalf("Responses text conversion changed unrelated fields: %v", got)
	}
	var finalAnswer []map[string]any
	if err := appendResponseInput(&finalAnswer, []any{
		map[string]any{"role": "assistant", "phase": "final_answer", "content": "synthetic final answer"},
		map[string]any{"type": "function_call", "call_id": "synthetic-next-call", "name": "lookup", "arguments": "{}"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(finalAnswer) != 2 || finalAnswer[0]["tool_calls"] != nil || finalAnswer[1]["phase"] != nil {
		t.Fatalf("new tool call was merged into final_answer: %v", finalAnswer)
	}
}

func TestResponsesReasoningSourcesPreservedOrRejected(t *testing.T) {
	cases := []struct {
		name string
		item map[string]any
		want map[string]any
	}{
		{name: "explicit-content-only", item: map[string]any{"reasoning_content": "native thought"}, want: map[string]any{"reasoning_content": "native thought"}},
		{name: "explicit-alias-only", item: map[string]any{"reasoning": "native alias"}, want: map[string]any{"reasoning": "native alias"}},
		{name: "two-explicit-fields", item: map[string]any{"reasoning_content": "native thought", "reasoning": "distinct alias"}, want: map[string]any{"reasoning_content": "native thought", "reasoning": "distinct alias"}},
		{name: "same-derived-content", item: map[string]any{"reasoning_content": "same thought", "reasoning": "distinct alias", "content": []any{map[string]any{"type": "reasoning_text", "text": "same thought"}}}, want: map[string]any{"reasoning_content": "same thought", "reasoning": "distinct alias"}},
		{name: "derived-summary", item: map[string]any{"reasoning": "distinct alias", "summary": []any{map[string]any{"type": "summary_text", "text": "derived thought"}}}, want: map[string]any{"reasoning_content": "derived thought", "reasoning": "distinct alias"}},
		{name: "empty-explicit-content", item: map[string]any{"reasoning_content": "", "reasoning": "distinct alias", "content": []any{map[string]any{"type": "reasoning_text", "text": "derived thought"}}}, want: map[string]any{"reasoning_content": "derived thought", "reasoning": "distinct alias"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.item["type"] = "reasoning"
			before, _ := json.Marshal(tc.item)
			body, _, err, _ := responsesToChat(mustResponseOrderJSON(t, map[string]any{"model": "glm-5.2", "input": []any{tc.item}}))
			if err != nil {
				t.Fatal(err)
			}
			var chat map[string]any
			if err := json.Unmarshal(body, &chat); err != nil {
				t.Fatal(err)
			}
			messages := chat["messages"].([]any)
			want := map[string]any{"role": "assistant"}
			for key, value := range tc.want {
				want[key] = value
			}
			if len(messages) != 1 || !reflect.DeepEqual(messages[0], want) {
				t.Fatalf("reasoning changed: got=%v want=%v", messages, want)
			}
			after, _ := json.Marshal(tc.item)
			if string(before) != string(after) {
				t.Fatal("conversion mutated reasoning input")
			}
		})
	}
	for _, source := range []string{"content", "summary"} {
		t.Run("conflicting-"+source, func(t *testing.T) {
			item := map[string]any{"type": "reasoning", "reasoning_content": "synthetic-explicit-private", "reasoning": "synthetic-alias-private", source: []any{map[string]any{"text": "synthetic-derived-private"}}}
			initial := []map[string]any{{"role": "assistant", "content": "existing history"}}
			before := mustResponseOrderJSON(t, initial)
			err := appendResponseInput(&initial, []any{map[string]any{"type": "function_call", "call_id": "synthetic-call", "name": "lookup", "arguments": "{}"}, item})
			if !errors.Is(err, upstream.ErrInvalidToolHistory) || string(before) != string(mustResponseOrderJSON(t, initial)) {
				t.Fatalf("conflicting input was accepted or partially committed: err=%v", err)
			}
			body, _, err, _ := responsesToChat(mustResponseOrderJSON(t, map[string]any{"model": "glm-5.2", "input": item}))
			if !errors.Is(err, upstream.ErrInvalidToolHistory) || body != nil || strings.Contains(err.Error(), "synthetic-") {
				t.Fatalf("conversion did not propagate a safe structural error: %v", err)
			}
		})
	}
}

func mustResponseOrderJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestResponsesConflictingReasoningSourcesNeverCallsUpstream(t *testing.T) {
	var requests atomic.Int32
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		requests.Add(1)
		return http.StatusOK, sseOK, true
	})
	h := newTestHandler(t, Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "synthetic-token", ExpiresAt: 9999999999}), Upstream: up})
	item := map[string]any{"type": "reasoning", "reasoning_content": "synthetic-explicit-private", "reasoning": "synthetic-alias-private", "content": []any{map[string]any{"type": "reasoning_text", "text": "synthetic-derived-private"}}}
	body := mustResponseOrderJSON(t, map[string]any{"model": "glm-5.2", "stream": true, "input": []any{item}})
	rec := doResponsesRequest(h, string(body))
	if rec.Code != http.StatusBadRequest || requests.Load() != 0 {
		t.Fatalf("status=%d upstream calls=%d body=%s", rec.Code, requests.Load(), rec.Body)
	}
	var envelope map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	apiError := envelope["error"].(map[string]any)
	if apiError["code"] != "invalid_tool_history" || apiError["message"] != "tool call history is incomplete or out of sequence" || strings.Contains(rec.Body.String(), "synthetic-") {
		t.Fatalf("unsafe or unclassified reasoning conflict error: %v", apiError)
	}
}

func TestInvalidToolHistoryNeverCallsUpstream(t *testing.T) {
	cases := []struct {
		name            string
		path            string
		explicitSession bool
	}{
		{name: "responses", path: "/v1/responses"},
		{name: "chat-inferred-session", path: "/v1/chat/completions"},
		{name: "chat-explicit-session", path: "/v1/chat/completions", explicitSession: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				requests.Add(1)
				return http.StatusOK, sseOK, true
			})
			h := newTestHandler(t, Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "synthetic-token", ExpiresAt: 9999999999}), Upstream: up})
			// Responses adds an explicit internal identity. Direct Chat without
			// one exercises the separate resolveSession error path because the
			// invalid block also precedes the first user in the inferred prefix.
			doc := map[string]any{"model": "glm-5.2", "stream": true, "input": []any{
				map[string]any{"type": "function_call", "call_id": "synthetic-missing", "name": "lookup", "arguments": `{"private":"synthetic-secret"}`},
				map[string]any{"role": "assistant", "content": "synthetic-private-history"},
				map[string]any{"role": "user", "content": "continue"},
			}}
			if tc.path == "/v1/chat/completions" {
				delete(doc, "input")
				doc["messages"] = []any{
					map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "synthetic-missing", "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"private":"synthetic-secret"}`}}}},
					map[string]any{"role": "assistant", "content": "synthetic-private-history"},
					map[string]any{"role": "user", "content": "continue"},
				}
			}
			if tc.explicitSession {
				doc["prompt_cache_key"] = "synthetic-explicit-session"
			}
			body, _ := json.Marshal(doc)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(string(body))))
			if rec.Code != http.StatusBadRequest || requests.Load() != 0 {
				t.Fatalf("status=%d upstream calls=%d body=%s", rec.Code, requests.Load(), rec.Body)
			}
			var envelope map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			apiError := envelope["error"].(map[string]any)
			if apiError["code"] != "invalid_tool_history" || apiError["message"] != "tool call history is incomplete or out of sequence" {
				t.Fatalf("unexpected error: %v", apiError)
			}
			if strings.Contains(rec.Body.String(), "synthetic-private-history") || strings.Contains(rec.Body.String(), "synthetic-secret") {
				t.Fatal("invalid-history response exposed conversation text")
			}
		})
	}
}

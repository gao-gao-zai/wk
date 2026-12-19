package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"workbuddy2api/internal/upstream"
)

func responsesToolNameFrame(t *testing.T, kind string, finish any, calls ...any) string {
	t.Helper()
	return protocolSyntheticFrame(t, kind, map[string]any{"tool_calls": calls}, finish)
}

func responsesToolNameCall(index int, id, name, arguments string) map[string]any {
	call := map[string]any{"index": index, "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}
	if id != "" {
		call["id"] = id
	}
	return call
}

func TestResponsesStreamFragmentedToolNames(t *testing.T) {
	first := responsesToolNameCall(7, "call-high", "lookup", `{"q":"x"}`)
	second := responsesToolNameCall(1, "call-low", "weather", `{}`)
	wire := responsesToolNameFrame(t, "delta", nil, responsesToolNameCall(7, "", "look", `{"q":`)) +
		protocolSyntheticFrame(t, "delta", map[string]any{"content": "synthetic "}, nil) +
		responsesToolNameFrame(t, "delta", nil, responsesToolNameCall(1, "call-low", "wea", `{}`)) +
		protocolSyntheticFrame(t, "delta", map[string]any{"content": "answer", "reasoning_content": "synthetic thought"}, nil) +
		responsesToolNameFrame(t, "delta", nil, responsesToolNameCall(1, "", "ther", ""), responsesToolNameCall(7, "call-high", "up", `"x"}`)) +
		responsesToolNameFrame(t, "message", nil, first, second) +
		responsesToolNameFrame(t, "message", "tool_calls", first, second) + "data: [DONE]\n\n"

	for _, mode := range []string{"structured", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			var saved map[string]any
			writer := &responsesStreamWriter{header: make(http.Header), dst: rec, onComplete: func(_ string, message map[string]any) error {
				if saved != nil || strings.Contains(rec.Body.String(), "event: response.output_item.done") {
					t.Fatal("history did not save exactly once before output_item.done")
				}
				saved = message
				return nil
			}}
			var sink http.ResponseWriter = writer
			if mode == "legacy" {
				sink = protocolLegacyWriter{writer}
			}
			if err := upstream.Stream(sink, strings.NewReader(wire)); err != nil {
				t.Fatal(err)
			}
			if !writer.terminalWritten || strings.Count(rec.Body.String(), "data: [DONE]") != 1 || saved == nil {
				t.Fatalf("missing history or terminal: %s", rec.Body.String())
			}

			wantIDs := []any{"call-high", "synthetic-protocol-item", "call-low", "synthetic-protocol-reasoning"}
			var ids []any
			var done []any
			var completed []any
			args := map[any]string{}
			finalArgs := map[any]any{}
			text := ""
			for _, event := range responseOrderEvents(t, rec.Body.String()) {
				switch event.name {
				case "response.output_item.added":
					item := event.data["item"].(map[string]any)
					if event.data["output_index"] != float64(len(ids)) {
						t.Fatalf("out-of-order item addition: %v", event.data)
					}
					ids = append(ids, item["id"])
					if item["type"] == "function_call" {
						want := map[any]string{"call-high": "lookup", "call-low": "weather"}
						if name, ok := want[item["id"]]; !ok || item["name"] != name || item["call_id"] != item["id"] || item["arguments"] != "" {
							t.Fatalf("tool opened with an incorrect name, ID or arguments: %v", item)
						}
					}
				case "response.function_call_arguments.delta":
					i := int(event.data["output_index"].(float64))
					if i >= len(ids) || event.data["item_id"] != ids[i] || event.data["call_id"] != ids[i] {
						t.Fatalf("arguments routed to an unopened or wrong item: %v", event.data)
					}
					args[ids[i]] += event.data["delta"].(string)
				case "response.function_call_arguments.done":
					finalArgs[event.data["item_id"]] = event.data["arguments"]
				case "response.output_text.delta":
					text += event.data["delta"].(string)
				case "response.output_item.done":
					done = append(done, event.data["item"])
				case "response.completed":
					completed = event.data["response"].(map[string]any)["output"].([]any)
				}
			}
			if !reflect.DeepEqual(ids, wantIDs) || len(done) != len(wantIDs) || !reflect.DeepEqual(done, completed) || text != "synthetic answer" {
				t.Fatalf("output order or content changed: ids=%v done=%v completed=%v text=%q", ids, done, completed, text)
			}
			calls := saved["tool_calls"].([]any)
			if len(calls) != 2 || calls[0].(map[string]any)["id"] != "call-low" || calls[1].(map[string]any)["id"] != "call-high" {
				t.Fatalf("history tool IDs or order changed: %v", calls)
			}
			for offset, outputIndex := range []int{2, 0} {
				wantCall := []map[string]any{second, first}[offset]
				item := done[outputIndex].(map[string]any)
				id := item["id"]
				want := wantCall["function"].(map[string]any)
				if id != wantCall["id"] || item["name"] != want["name"] || item["arguments"] != want["arguments"] || args[id] != want["arguments"] || finalArgs[id] != want["arguments"] || !reflect.DeepEqual(calls[offset].(map[string]any)["function"], want) {
					t.Fatalf("tool output or history changed: item=%v deltas=%v finalArgs=%v saved=%v", item, args, finalArgs, calls[offset])
				}
			}
		})
	}
}

func TestResponsesStreamFlushesNamedToolsAtFinish(t *testing.T) {
	rec := httptest.NewRecorder()
	writer := &responsesStreamWriter{header: make(http.Header), dst: rec}
	write := func(frame string) {
		t.Helper()
		if _, err := io.WriteString(writer, frame); err != nil {
			t.Fatal(err)
		}
	}
	write(protocolSyntheticFrame(t, "delta", map[string]any{"content": "first"}, nil))
	write(responsesToolNameFrame(t, "delta", nil, responsesToolNameCall(0, "call-0", "look", `{}`)))
	write(protocolSyntheticFrame(t, "delta", map[string]any{"content": " more"}, nil))
	if body := rec.Body.String(); strings.Contains(body, `"function_call"`) || !strings.Contains(body, `"delta":" more"`) {
		t.Fatalf("partial tool opened or existing text was buffered: %s", body)
	}
	write(responsesToolNameFrame(t, "delta", "tool_calls", responsesToolNameCall(0, "", "up", "")))
	if body := rec.Body.String(); !strings.Contains(body, `"name":"lookup"`) || strings.Contains(body, "response.output_item.done") || strings.Contains(body, "response.completed") {
		t.Fatalf("finish did not open the tool before the terminal event: %s", body)
	}
	write("data: [DONE]\n\n")
}

func TestResponsesStreamFailureDiscardsPendingTools(t *testing.T) {
	prefix := responsesToolNameFrame(t, "delta", nil, responsesToolNameCall(0, "call-0", "look", `{"q":`))
	for _, tc := range []struct {
		name string
		tail io.Reader
	}{
		{"interrupted", &chatReadError{err: io.ErrUnexpectedEOF}},
		{"truncated", strings.NewReader("")},
		{"business-error", strings.NewReader("data: {\"error\":{\"message\":\"synthetic failure\"}}\n\ndata: [DONE]\n\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			saves := 0
			writer := &responsesStreamWriter{header: make(http.Header), dst: rec, onComplete: func(string, map[string]any) error { saves++; return nil }}
			if err := upstream.Stream(writer, io.MultiReader(strings.NewReader(prefix), tc.tail)); err == nil {
				t.Fatal("unfinished tool stream succeeded")
			}
			body := rec.Body.String()
			if saves != 0 || writer.terminalWritten || strings.Count(body, "event: response.failed") != 1 || strings.Count(body, "data: [DONE]") != 1 || strings.Contains(body, "event: response.output_item.") || strings.Contains(body, "event: response.function_call_arguments.") || strings.Contains(body, "event: response.completed") {
				t.Fatalf("failure emitted pending tools, completed the response or saved history: %s", body)
			}
		})
	}
}

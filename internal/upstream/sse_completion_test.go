package upstream

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func completionFrame(t *testing.T, choice map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": "completion-fixture", "choices": []any{choice}})
	if err != nil {
		t.Fatal(err)
	}
	return "data: " + string(raw) + "\n\n"
}

func completionToolFrame(t *testing.T, index int, args string) string {
	t.Helper()
	return completionFrame(t, map[string]any{"index": 0, "delta": map[string]any{
		"tool_calls": []any{map[string]any{"index": index, "id": "call-fixture-" + strconv.Itoa(index), "type": "function",
			"function": map[string]any{"name": "fixture", "arguments": args}}},
	}})
}

func TestAggregateBoundsCompleteToolArguments(t *testing.T) {
	for _, textBytes := range []int{0, 128 << 10} {
		t.Run(map[bool]string{true: "arguments_only", false: "shared_text_budget"}[textBytes == 0], func(t *testing.T) {
			// A complete, valid object rules out malformed-argument rejection as
			// the reason for failure. Every individual SSE line stays below 1 MiB.
			args := `{"payload":"` + strings.Repeat("x", maxAccumulatedBytes-textBytes) + `"}`
			if !json.Valid([]byte(args)) {
				t.Fatal("invalid fixture arguments")
			}
			var stream strings.Builder
			if textBytes > 0 {
				stream.WriteString(completionFrame(t, map[string]any{"delta": map[string]any{"content": strings.Repeat("y", textBytes)}}))
			}
			for offset := 0; offset < len(args); offset += 64 << 10 {
				end := min(offset+(64<<10), len(args))
				stream.WriteString(completionToolFrame(t, 0, args[offset:end]))
			}
			stream.WriteString(completionFrame(t, map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}))
			stream.WriteString("data: [DONE]\n\n")
			_, err := Aggregate(strings.NewReader(stream.String()))
			if !errors.Is(err, errAccumulatedTooLarge) {
				t.Fatalf("err=%v, want accumulator limit", err)
			}
		})
	}
}

func TestAggregateRejectsTruncatedToolCompletion(t *testing.T) {
	for _, ending := range []string{"", "data: [DONE]\n\n"} {
		for _, args := range []string{`{"x":`, `{"x":1}`} {
			stream := completionToolFrame(t, 0, args) + ending
			if _, err := Aggregate(strings.NewReader(stream)); err == nil {
				t.Fatalf("accepted tool without finish marker: done=%t valid_args=%t", ending != "", json.Valid([]byte(args)))
			}
		}
		stream := completionToolFrame(t, 0, `{"x":`) +
			completionFrame(t, map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}) + ending
		if _, err := Aggregate(strings.NewReader(stream)); err == nil {
			t.Fatalf("accepted malformed arguments with finish marker: done=%t", ending != "")
		}
	}
}

func TestAggregateRequiresTextCompletionMarker(t *testing.T) {
	text := completionFrame(t, map[string]any{"delta": map[string]any{"content": "partial"}})
	if _, err := Aggregate(strings.NewReader(text)); err == nil {
		t.Fatal("clean EOF without finish or DONE was reported as success")
	}
	// Preserve compatible providers which use either terminal convention.
	for _, ending := range []string{
		"data: [DONE]\n\n",
		completionFrame(t, map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}),
	} {
		if _, err := Aggregate(strings.NewReader(text + ending)); err != nil {
			t.Fatalf("explicit terminal marker rejected: %v", err)
		}
	}
}

func TestAggregateCompletedParallelAndLegacyTools(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		var stream string
		if legacy {
			stream = completionFrame(t, map[string]any{"delta": map[string]any{"function_call": map[string]any{"name": "legacy", "arguments": `{"x":1}`}}})
		} else {
			stream = completionToolFrame(t, 1, `{"b":`) + completionToolFrame(t, 0, `{"a":1}`) + completionToolFrame(t, 1, `2}`)
		}
		stream += completionFrame(t, map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"})
		resp, err := Aggregate(strings.NewReader(stream))
		if err != nil {
			t.Fatalf("legacy=%t: %v", legacy, err)
		}
		message := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
		calls := message["tool_calls"].([]map[string]any)
		want := 2
		if legacy {
			want = 1
		}
		if len(calls) != want {
			t.Fatalf("legacy=%t calls=%d want=%d", legacy, len(calls), want)
		}
		for i, call := range calls {
			fn := call["function"].(map[string]any)
			if !legacy {
				wantArgs := []string{`{"a":1}`, `{"b":2}`}
				if call["id"] != "call-fixture-"+strconv.Itoa(i) || fn["name"] != "fixture" || fn["arguments"] != wantArgs[i] {
					t.Fatalf("parallel call %d was mixed up: %v", i, call)
				}
			}
			if !json.Valid([]byte(fn["arguments"].(string))) {
				t.Fatal("completed arguments were damaged")
			}
		}
	}
}

func TestSSEBusinessErrorsStopBeforeLaterContent(t *testing.T) {
	before := completionFrame(t, map[string]any{"delta": map[string]any{"content": "before-error"}, "finish_reason": "stop"})
	after := completionFrame(t, map[string]any{"delta": map[string]any{"content": "after-error"}, "finish_reason": "stop"})
	for _, envelope := range []string{
		`{"code":11128,"msg":"blocked"}`,
		`{"code":11128,"msg":"blocked","error":null}`,
		`{"code":"11140","msg":"blocked"}`,
		`{"data":{"code":11148,"msg":"blocked"}}`,
		`{"error":{"code":11128,"message":"blocked"}}`,
	} {
		for _, prefix := range []string{"", before} {
			stream := prefix + "data: " + envelope + "\n\n" + after + "data: [DONE]\n\n"
			if _, err := Aggregate(strings.NewReader(stream)); err == nil {
				t.Fatalf("aggregate swallowed %s", envelope)
			}
			rec := httptest.NewRecorder()
			if err := Stream(rec, strings.NewReader(stream)); err == nil {
				t.Fatalf("stream swallowed %s", envelope)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"error"`) || !strings.Contains(body, `"code"`) || strings.Contains(body, "after-error") {
				t.Fatalf("business error not terminal: %s", body)
			}
			if prefix != "" && !strings.Contains(body, "before-error") {
				t.Fatal("content before error was lost")
			}
			if strings.Count(body, "data: [DONE]") != 1 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
				t.Fatal("error must precede exactly one DONE")
			}
		}
	}
}

func TestSSEDoesNotTreatCodesInsideContentAsBusinessErrors(t *testing.T) {
	stream := completionFrame(t, map[string]any{"delta": map[string]any{"content": `{"code":11128}`}, "finish_reason": "stop"}) +
		"data: {\"code\":0,\"error\":null,\"usage\":{\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	if _, err := Aggregate(strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if err := Stream(httptest.NewRecorder(), strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
}

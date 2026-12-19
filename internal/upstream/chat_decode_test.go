package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type unifiedEventWriter struct {
	header     http.Header
	events     []ChatEvent
	onEvent    func(ChatEvent) error
	wireWrites int
}

func (w *unifiedEventWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (*unifiedEventWriter) WriteHeader(int) {}
func (w *unifiedEventWriter) Write(p []byte) (int, error) {
	w.wireWrites++
	return 0, errors.New("unexpected Chat serialization")
}
func (w *unifiedEventWriter) WriteChatEvent(event ChatEvent) error {
	if w.onEvent != nil {
		if err := w.onEvent(event); err != nil {
			return err
		}
	}
	// The contract lends frames only for this call. Retain a private copy.
	if event.Frame != nil {
		raw, _ := json.Marshal(event.Frame)
		var frame map[string]any
		_ = json.Unmarshal(raw, &frame)
		event.Frame = frame
	}
	w.events = append(w.events, event)
	return nil
}
func unifiedFrame(t *testing.T, frame map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return "data: " + string(raw) + "\n\n"
}
func unifiedMessage(result map[string]any) map[string]any {
	return result["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
}
func unifiedCollectedWire(t *testing.T, events []ChatEvent) string {
	t.Helper()
	var out strings.Builder
	for _, event := range events {
		if event.Kind == ChatEnd {
			out.WriteString("data: [DONE]\n\n")
		} else {
			out.WriteString(unifiedFrame(t, event.Frame))
		}
	}
	return out.String()
}

func TestUnifiedChatSnapshotsShareDeltaSemantics(t *testing.T) {
	tool := func(args string) []any {
		return []any{map[string]any{"index": 7, "id": "call-seven", "type": "function", "function": map[string]any{"name": "lookup", "arguments": args}}}
	}
	frame := func(kind, text, reasoning, refusal, args string, finish any) string {
		return unifiedFrame(t, map[string]any{"id": "snapshot-fixture", "created": 123, "model": "synthetic", "choices": []any{map[string]any{"index": 0, kind: map[string]any{"content": text, "reasoning_content": reasoning, "refusal": refusal, "tool_calls": tool(args)}, "finish_reason": finish}}})
	}
	wire := frame("delta", "a", "r", "den", `{"a":`, nil) +
		frame("message", "ab", "rs", "deny", `{"a":1}`, nil) +
		frame("message", "ab", "rs", "deny", `{"a":1}`, "tool_calls") + "data: [DONE]\n\n"
	aggregate, err := Aggregate(strings.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	message := unifiedMessage(aggregate)
	if message["content"] != "ab" || message["reasoning_content"] != "rs" || message["refusal"] != "deny" {
		t.Fatalf("snapshot text duplicated or lost: %v", message)
	}
	calls := message["tool_calls"].([]map[string]any)
	if len(calls) != 1 || calls[0]["function"].(map[string]any)["arguments"] != `{"a":1}` {
		t.Fatalf("snapshot tool duplicated: %v", calls)
	}
	writer := &unifiedEventWriter{}
	if err := Stream(writer, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	if writer.wireWrites != 0 {
		t.Fatal("structured sink used serialized Chat bytes")
	}
	streamAggregate, err := Aggregate(strings.NewReader(unifiedCollectedWire(t, writer.events)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(message, unifiedMessage(streamAggregate)) {
		t.Fatalf("shared semantics diverged: %v vs %v", message, unifiedMessage(streamAggregate))
	}
}

func TestUnifiedChatDeltaAndSnapshotInSameFrame(t *testing.T) {
	call := func(args string) []any {
		return []any{map[string]any{"index": 1, "id": "one", "function": map[string]any{"name": "lookup", "arguments": args}}}
	}
	wire := unifiedFrame(t, map[string]any{"choices": []any{map[string]any{
		"index":         0,
		"delta":         map[string]any{"content": "a", "reasoning_content": "r", "tool_calls": call(`{"a":`)},
		"message":       map[string]any{"content": "ab", "reasoning_content": "rs", "tool_calls": call(`{"a":1}`)},
		"finish_reason": "tool_calls",
	}}}) + "data: [DONE]\n\n"
	writer := &unifiedEventWriter{}
	if err := Stream(writer, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	var names, ids int
	var args, text, reasoning strings.Builder
	for _, event := range writer.events {
		choices, _ := event.Frame["choices"].([]any)
		for _, raw := range choices {
			delta := raw.(map[string]any)["delta"].(map[string]any)
			text.WriteString(contentText(delta["content"]))
			reasoning.WriteString(contentText(delta["reasoning_content"]))
			calls, _ := delta["tool_calls"].([]any)
			for _, rawCall := range calls {
				c := rawCall.(map[string]any)
				fn, _ := c["function"].(map[string]any)
				if fn["name"] != nil {
					names++
				}
				if c["id"] != nil {
					ids++
				}
				args.WriteString(contentText(fn["arguments"]))
			}
		}
	}
	if text.String() != "ab" || reasoning.String() != "rs" || args.String() != `{"a":1}` || names != 1 || ids != 1 {
		t.Fatalf("mixed delta/snapshot duplicated: text=%q reasoning=%q args=%q names=%d ids=%d", text.String(), reasoning.String(), args.String(), names, ids)
	}
}

func TestUnifiedChatRejectsConflictingToolSnapshot(t *testing.T) {
	for _, conflict := range []string{"arguments", "id", "name"} {
		t.Run(conflict, func(t *testing.T) {
			call := map[string]any{"index": 1, "id": "one", "function": map[string]any{"name": "lookup", "arguments": `{"a":1}`}}
			delta := unifiedFrame(t, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{call}}}}})
			if conflict == "id" {
				call["id"] = "two"
			} else {
				call["function"].(map[string]any)[conflict] = map[string]string{"arguments": `{"a":2}`, "name": "other"}[conflict]
			}
			snapshot := unifiedFrame(t, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"tool_calls": []any{call}}, "finish_reason": "tool_calls"}}})
			wire := delta + snapshot + "data: [DONE]\n\n"
			if _, err := Aggregate(strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
				t.Fatalf("aggregate conflict=%v", err)
			}
			writer := &unifiedEventWriter{}
			if err := Stream(writer, strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
				t.Fatalf("stream conflict=%v", err)
			}
			if len(writer.events) != 3 || writer.events[1].Kind != ChatFailure || writer.events[2].Kind != ChatEnd {
				t.Fatalf("conflict reported as completion: %v", writer.events)
			}
		})
	}
}

func TestUnifiedChatFirstFrameIndexOverflow(t *testing.T) {
	choices := make([]any, maxChatSemanticIndexes+1)
	for i := range choices {
		choices[i] = map[string]any{"index": i}
	}
	raw, err := json.Marshal(map[string]any{"choices": choices})
	if err != nil {
		t.Fatal(err)
	}
	wire := "data: " + string(raw) + "\n\n"
	w := &unifiedEventWriter{}
	if err := Stream(w, strings.NewReader(wire)); !errors.Is(err, errAccumulatedTooLarge) {
		t.Fatalf("wanted budget error, got %v", err)
	}
	if len(w.events) != 2 || w.events[0].Kind != ChatFailure || w.events[0].Frame["error"].(map[string]any)["code"] != "response_too_large" || w.events[1].Kind != ChatEnd {
		t.Fatal("wrong overflow terminal events")
	}
}

func TestUnifiedChatEndMarkersAndFailureAreDistinct(t *testing.T) {
	text := completionFrame(t, map[string]any{"delta": map[string]any{"content": "partial"}})
	finish := completionFrame(t, map[string]any{"delta": map[string]any{}, "finish_reason": "stop"})
	for _, tc := range []struct {
		name, ending                             string
		synthesized, aggregateFails, streamFails bool
	}{
		{"text_eof", "", true, true, false},
		{"finish_eof", finish, true, false, false},
		{"explicit_done", "data: [DONE]\n\n", false, false, false},
		{"error_then_done", "data: {\"error\":{\"message\":\"synthetic failure\"}}\n\ndata: [DONE]\n\n", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &unifiedEventWriter{}
			err := Stream(writer, strings.NewReader(text+tc.ending))
			if (err != nil) != tc.streamFails {
				t.Fatalf("stream err=%v", err)
			}
			_, err = Aggregate(strings.NewReader(text + tc.ending))
			if (err != nil) != tc.aggregateFails {
				t.Fatalf("aggregate err=%v", err)
			}
			end := writer.events[len(writer.events)-1]
			if end.Kind != ChatEnd || end.Synthesized != tc.synthesized {
				t.Fatalf("end=%v", end)
			}
			failures := 0
			for _, e := range writer.events {
				if e.Kind == ChatFailure {
					failures++
				}
			}
			if failures != map[bool]int{true: 1, false: 0}[tc.streamFails] {
				t.Fatalf("failure count=%d", failures)
			}
		})
	}
}

func TestUnifiedChatFallbackAndFieldPresence(t *testing.T) {
	for _, tc := range []struct{ name, content, reasoning, refusal, want string }{
		{"refusal", "", "thought", "denied", "denied"},
		{"reasoning", "", "thought", "", "thought"},
		{"body", "answer", "thought", "denied", "answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := completionFrame(t, map[string]any{"delta": map[string]any{"content": tc.content, "reasoning_content": tc.reasoning, "refusal": tc.refusal}}) + completionFrame(t, map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}) + "data: [DONE]\n\n"
			writer := &unifiedEventWriter{}
			if err := Stream(writer, strings.NewReader(wire)); err != nil {
				t.Fatal(err)
			}
			var content strings.Builder
			for _, event := range writer.events {
				if event.Kind != ChatFrame {
					continue
				}
				if event.Frame["usage"] != nil {
					t.Fatal("missing usage became known usage")
				}
				choices, _ := event.Frame["choices"].([]any)
				for _, c := range choices {
					content.WriteString(contentText(c.(map[string]any)["delta"].(map[string]any)["content"]))
				}
			}
			if content.String() != tc.want {
				t.Fatalf("content=%q want %q", content.String(), tc.want)
			}
		})
	}
	writer := &unifiedEventWriter{}
	wire := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\",\"tool_calls\":[{\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	writer.onEvent = func(event ChatEvent) error {
		if event.Kind == ChatFrame {
			choice := event.Frame["choices"].([]any)[0].(map[string]any)
			if _, exists := choice["index"]; exists {
				t.Fatal("missing choice index was synthesized")
			}
			call := choice["delta"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
			if _, exists := call["index"]; exists {
				t.Fatal("missing tool index was synthesized")
			}
		}
		return nil
	}
	if err := Stream(writer, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
}

type unifiedStepReader struct {
	frames []string
	reads  atomic.Int32
	err    error
}

func (r *unifiedStepReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	if len(r.frames) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	frame := r.frames[0]
	n := copy(p, frame)
	if n == len(frame) {
		r.frames = r.frames[1:]
	} else {
		r.frames[0] = frame[n:]
	}
	return n, nil
}
func TestUnifiedChatBackpressureAndSinkCancellation(t *testing.T) {
	frame := completionFrame(t, map[string]any{"delta": map[string]any{"content": "ok"}})
	reader := &unifiedStepReader{frames: []string{frame, "data: [DONE]\n\n"}}
	entered, release := make(chan struct{}), make(chan struct{})
	writer := &unifiedEventWriter{onEvent: func(event ChatEvent) error {
		if event.Kind == ChatFrame {
			close(entered)
			<-release
		}
		return nil
	}}
	result := make(chan error, 1)
	go func() { result <- Stream(writer, reader) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no frame delivered")
	}
	reads := reader.reads.Load()
	close(release)
	if reads != 1 {
		t.Fatalf("read past blocked consumer: %d reads", reads)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not resume")
	}
	reader = &unifiedStepReader{frames: []string{frame, "data: [DONE]\n\n"}}
	writer = &unifiedEventWriter{onEvent: func(ChatEvent) error { return context.Canceled }}
	if err := Stream(writer, reader); !errors.Is(err, context.Canceled) || reader.reads.Load() != 1 {
		t.Fatalf("canceled sink: err=%v reads=%d", err, reader.reads.Load())
	}
}
func TestUnifiedChatReadErrorAndTerminalWriteError(t *testing.T) {
	frame := completionFrame(t, map[string]any{"delta": map[string]any{"content": "ok"}})
	writer := &unifiedEventWriter{}
	if err := Stream(writer, &unifiedStepReader{frames: []string{frame}, err: context.Canceled}); !errors.Is(err, context.Canceled) {
		t.Fatalf("read cancellation=%v", err)
	}
	if len(writer.events) != 3 || writer.events[1].Kind != ChatFailure || writer.events[2].Kind != ChatEnd {
		t.Fatalf("canceled read became success: %v", writer.events)
	}
	terminalErr := errors.New("synthetic terminal write failure")
	ends := 0
	writer = &unifiedEventWriter{onEvent: func(event ChatEvent) error {
		if event.Kind == ChatEnd {
			ends++
			return terminalErr
		}
		return nil
	}}
	if err := Stream(writer, strings.NewReader(frame+"data: [DONE]\n\n")); !errors.Is(err, terminalErr) || ends != 1 {
		t.Fatalf("terminal error=%v ends=%d", err, ends)
	}
}
func TestUnifiedChatBoundsAndLegacyNoise(t *testing.T) {
	oversized := "data: " + strings.Repeat("x", maxSSELineBytes) + "\n"
	if _, err := Aggregate(strings.NewReader(oversized)); !errors.Is(err, errSSELineTooLong) {
		t.Fatalf("aggregate frame bound=%v", err)
	}
	if err := Stream(&unifiedEventWriter{}, strings.NewReader(oversized)); !errors.Is(err, errSSELineTooLong) {
		t.Fatalf("stream frame bound=%v", err)
	}
	var wire strings.Builder
	for i := 0; i < 128; i++ {
		wire.WriteString(completionFrame(t, map[string]any{"delta": map[string]any{"reasoning_content": strings.Repeat("r", 64<<10)}}))
	}
	wire.WriteString(completionFrame(t, map[string]any{"delta": map[string]any{"refusal": "x"}, "finish_reason": "stop"}))
	wire.WriteString("data: [DONE]\n\n")
	if _, err := Aggregate(strings.NewReader(wire.String())); !errors.Is(err, errAccumulatedTooLarge) {
		t.Fatalf("aggregate total bound=%v", err)
	}
	writer := &unifiedEventWriter{}
	if err := Stream(writer, strings.NewReader(wire.String())); err == nil {
		t.Fatal("stream exceeded shared budget")
	}
	last := writer.events[len(writer.events)-2]
	if last.Kind != ChatFailure || last.Frame["error"].(map[string]any)["code"] != "response_too_large" {
		t.Fatalf("overflow missing failure: %v", last)
	}
	noise := ": comment\n\ndata: invalid-json\n\n" + completionFrame(t, map[string]any{"delta": map[string]any{"content": "ok"}}) + "data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if err := Stream(rec, strings.NewReader(noise)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), ": comment\n") || !strings.Contains(rec.Body.String(), "data: invalid-json\n\n") {
		t.Fatal("legacy Chat noise compatibility changed")
	}
	writer = &unifiedEventWriter{}
	if err := Stream(writer, strings.NewReader(noise)); err != nil || len(writer.events) != 2 {
		t.Fatalf("structured noise handling: events=%d err=%v", len(writer.events), err)
	}
}

func TestUnifiedChatMetadataAndEmptyIndexesAreBounded(t *testing.T) {
	for _, kind := range []string{"name_fragments", "tool_ids", "empty_choices", "empty_tools"} {
		t.Run(kind, func(t *testing.T) {
			var wire strings.Builder
			switch kind {
			case "name_fragments", "tool_ids":
				for i := 0; i < 130; i++ {
					call := map[string]any{"index": 0, "function": map[string]any{"name": strings.Repeat("n", 64<<10), "arguments": ""}}
					if kind == "tool_ids" {
						call = map[string]any{"index": i, "id": fmt.Sprintf("%08d", i) + strings.Repeat("i", (64<<10)-8), "function": map[string]any{"arguments": ""}}
					}
					wire.WriteString(completionFrame(t, map[string]any{"delta": map[string]any{"tool_calls": []any{call}}}))
				}
			case "empty_choices", "empty_tools":
				for i := 0; i <= maxChatSemanticIndexes; i++ {
					choice := map[string]any{"index": i, "delta": map[string]any{}}
					if kind == "empty_tools" {
						choice = map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": i}}}}
					}
					wire.WriteString(completionFrame(t, choice))
				}
			}
			wire.WriteString("data: [DONE]\n\n")
			if _, err := Aggregate(strings.NewReader(wire.String())); !errors.Is(err, errAccumulatedTooLarge) {
				t.Fatalf("unbounded %s: aggregate err=%v", kind, err)
			}
			writer := &unifiedEventWriter{}
			if err := Stream(writer, strings.NewReader(wire.String())); !errors.Is(err, errAccumulatedTooLarge) {
				t.Fatalf("unbounded %s: stream err=%v", kind, err)
			}
			failure := writer.events[len(writer.events)-2]
			if failure.Kind != ChatFailure || failure.Frame["error"].(map[string]any)["code"] != "response_too_large" {
				t.Fatalf("metadata limit became success: %v", failure)
			}
		})
	}
}

func TestUnifiedChatOverflowingUsageKeepsFrame(t *testing.T) {
	const tail = "\n\ndata: " + `{"choices":[{"delta":{"content":"last"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		event string
		fail  bool
	}{
		{`"choices":[{"delta":{"content":"first"}}]`, false},
		{`"error":{"message":"failed"}`, true},
		{`"code":11128,"msg":"failed"`, true},
		{`"choices":[{"index":1e400,"delta":{"content":"bad"}}]`, true},
	} {
		wire := "data: {" + tc.event + `,"usage":{"prompt_tokens":1e400,"credit":0.25}}` + tail
		result, aggErr := Aggregate(strings.NewReader(wire))
		sink := &unifiedEventWriter{}
		streamErr := Stream(sink, strings.NewReader(wire))
		if (aggErr != nil) != tc.fail || (streamErr != nil) != tc.fail {
			t.Fatalf("%s: %v %v", tc.event, aggErr, streamErr)
		}
		if tc.fail {
			if len(sink.events) < 1 || sink.events[0].Kind != ChatFailure {
				t.Fatalf("error frame lost: %v", sink.events)
			}
		} else {
			if unifiedMessage(result)["content"] != "firstlast" || result["usage"].(map[string]any)["credit"] != 0.25 {
				t.Fatalf("lost frame %v", result)
			}
			raw := unifiedCollectedWire(t, sink.events)
			if !strings.Contains(raw, "first") || strings.Contains(raw, "1e400") {
				t.Fatalf("stream %s", raw)
			}
		}
	}
}

package upstream

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestChatToolNameFragmentsAndRepeatedSnapshots(t *testing.T) {
	call := func(index int, id, name, args string) map[string]any {
		out := map[string]any{"index": index, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
		if id != "" {
			out["id"] = id
		}
		return out
	}
	frame := func(kind string, finish any, calls ...map[string]any) string {
		return completionFrame(t, map[string]any{
			"index": 0, kind: map[string]any{"tool_calls": calls}, "finish_reason": finish,
		})
	}

	first := call(0, "first-id", "lookup", "{\"query\":1}")
	second := call(1, "second-id", "gogo", "{}")
	wire := frame("delta", nil, call(1, "second-id", "go", "{"), call(0, "first-id", "look", "{\"query\":")) +
		frame("delta", nil, call(0, "", "up", "1}"), call(1, "", "go", "}")) +
		frame("message", nil, first, second) +
		frame("message", "tool_calls", first, second) + "data: [DONE]\n\n"

	aggregate, err := Aggregate(strings.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{first, second}
	if got := unifiedMessage(aggregate)["tool_calls"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregated calls = %v, want %v", got, want)
	}

	writer := &unifiedEventWriter{}
	if err := Stream(writer, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	streamAggregate, err := Aggregate(strings.NewReader(unifiedCollectedWire(t, writer.events)))
	if err != nil {
		t.Fatal(err)
	}
	if got := unifiedMessage(streamAggregate)["tool_calls"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("streamed calls = %v, want %v", got, want)
	}
}

func TestChatToolNameSnapshotMustMatchAllFragments(t *testing.T) {
	frame := func(kind, name string, finish any) string {
		call := map[string]any{"index": 0, "function": map[string]any{"name": name}}
		return completionFrame(t, map[string]any{
			"index": 0, kind: map[string]any{"tool_calls": []any{call}}, "finish_reason": finish,
		})
	}
	for _, name := range []string{"up", "lookup_other"} {
		t.Run(name, func(t *testing.T) {
			wire := frame("delta", "look", nil) + frame("delta", "up", nil) +
				frame("message", name, "tool_calls") + "data: [DONE]\n\n"
			if _, err := Aggregate(strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
				t.Fatalf("aggregate conflict = %v", err)
			}
			if err := Stream(&unifiedEventWriter{}, strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
				t.Fatalf("stream conflict = %v", err)
			}
		})
	}
}

func TestChatToolNameRepeatedAlongsideArguments(t *testing.T) {
	for _, tc := range []struct{ label, name, declared, snapshot, want, suffix string }{
		{"repeated complete name", "lookup", "", "", "lookup", ""},
		{"repeated with snapshot", "lookup", "", "lookup", "lookup", ""},
		{"declared repeated fragment", "go", "gogo", "", "gogo", ""},
		{"declared full name", "go", "go", "", "go", ""},
		{"confirmed repeated fragment", "go", "", "gogo", "gogo", ""},
		{"repeated prefix of longer tool", "go", "gogo_tool", "", "gogo_tool", "_tool"},
		{"repeated prefix with snapshot", "go", "gogo_tool", "gogo_tool", "gogo_tool", "_tool"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			call := func(kind, id, name, args string, finish any) string {
				c := map[string]any{"index": 0, "function": map[string]any{"name": name, "arguments": args}}
				if id != "" {
					c["id"] = id
				}
				return completionFrame(t, map[string]any{kind: map[string]any{"tool_calls": []any{c}}, "finish_reason": finish})
			}
			var end any = "tool_calls"
			if tc.snapshot != "" {
				end = nil
			}
			wire := call("delta", "one", tc.name, "{", nil)
			if tc.suffix != "" {
				wire += call("delta", "one", tc.name, "}", nil) + call("delta", "", tc.suffix, "", end)
			} else {
				wire += call("delta", "one", tc.name, "}", end)
			}
			if tc.snapshot != "" {
				wire += call("message", "one", tc.snapshot, "{}", "tool_calls")
			}
			wire += "data: [DONE]\n\n"
			doc := map[string]any{"tools": []any{map[string]any{"function": map[string]any{"name": tc.declared}}}}
			output := NewChatOutput(doc, "")
			result, err := output.Aggregate(strings.NewReader(wire))
			if err != nil {
				t.Fatal(err)
			}
			got := unifiedMessage(result)["tool_calls"].([]map[string]any)[0]["function"].(map[string]any)
			if got["name"] != tc.want || got["arguments"] != "{}" {
				t.Fatalf("aggregate = %v", got)
			}
			writer := &unifiedEventWriter{}
			if err := output.Stream(writer, strings.NewReader(wire), false); err != nil {
				t.Fatal(err)
			}
			var names, args, ids strings.Builder
			for _, event := range writer.events {
				choices, _ := event.Frame["choices"].([]any)
				for _, choice := range choices {
					calls, _ := choice.(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)
					for _, raw := range calls {
						c := raw.(map[string]any)
						fn, _ := c["function"].(map[string]any)
						names.WriteString(contentText(fn["name"]))
						args.WriteString(contentText(fn["arguments"]))
						ids.WriteString(contentText(c["id"]))
					}
				}
			}
			if names.String() != tc.want || ids.String() != "one" || args.String() != "{}" {
				t.Fatalf("streamed %q %q %q", names.String(), ids.String(), args.String())
			}
		})
	}
}

func TestChatToolNameConflictingDeltaIDs(t *testing.T) {
	wire := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"lookup","arguments":"{"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	if _, err := Aggregate(strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
		t.Fatalf("aggregate err=%v", err)
	}
	sink := &unifiedEventWriter{}
	if err := Stream(sink, strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
		t.Fatalf("stream err=%v", err)
	}
	if len(sink.events) != 3 || sink.events[1].Kind != ChatFailure || sink.events[2].Kind != ChatEnd {
		t.Fatalf("events=%v", sink.events)
	}
}

func TestChatToolNameDuplicateIDAcrossIndexes(t *testing.T) {
	wire := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"lookup","arguments":"{}"}},{"index":1,"id":"a","function":{"name":"weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	if _, err := Aggregate(strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
		t.Fatalf("aggregate err=%v", err)
	}
	sink := &unifiedEventWriter{}
	if err := Stream(sink, strings.NewReader(wire)); !errors.Is(err, errConflictingToolSnapshot) {
		t.Fatalf("stream err=%v", err)
	}
	if len(sink.events) != 2 || sink.events[0].Kind != ChatFailure || sink.events[1].Kind != ChatEnd {
		t.Fatalf("events=%v", sink.events)
	}
}

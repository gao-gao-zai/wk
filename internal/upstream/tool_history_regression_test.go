package upstream

import (
	"encoding/json"
	"reflect"
	"testing"
)

// This is the captured conversation shape with synthetic content only. Both
// calls have results, so orphan cleanup alone cannot repair the interruption.
func TestPrepareBodyPreservesAssistantFragmentsBeforeFirstToolResult(t *testing.T) {
	input := `{"model":"glm-5.3","messages":[
		{"role":"user","content":"inspect the fixture"},
		{"role":"assistant","content":"","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"inspect","arguments":"{}"}}]},
		{"role":"assistant","reasoning_content":"original thinking","reasoning":"original alias"},
		{"role":"assistant","content":[{"type":"text","text":"explanation","cache_control":{"type":"ephemeral"}},{"type":"image_url","image_url":{"url":"https://example.invalid/fixture.png","detail":"low"}}]},
		{"role":"tool","tool_call_id":"fixture-call","content":"fixture result"}]}`
	prepared, err := PrepareBodyOpt([]byte(input), false)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(prepared, &doc); err != nil {
		t.Fatal(err)
	}
	messages := doc["messages"].([]any)
	var head map[string]any
	for i, raw := range messages {
		m := raw.(map[string]any)
		calls, _ := m["tool_calls"].([]any)
		if len(calls) == 0 {
			continue
		}
		head = m
		if i+1 == len(messages) || messages[i+1].(map[string]any)["role"] != "tool" {
			t.Fatal("tool result is separated from its call by assistant fragments")
		}
		break
	}
	if head == nil {
		t.Fatal("call was removed instead of repaired")
	}
	parts, ok := head["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("structured content was flattened or dropped: %T", head["content"])
	}
	wantText := map[string]any{"type": "text", "text": "explanation", "cache_control": map[string]any{"type": "ephemeral"}}
	if !reflect.DeepEqual(parts[0], wantText) || head["reasoning_content"] != "original thinking" || head["reasoning"] != "original alias" {
		t.Fatal("assistant content or thinking was lost")
	}
}

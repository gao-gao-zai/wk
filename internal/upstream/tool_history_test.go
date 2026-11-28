package upstream

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func historyFixture() []any {
	return []any{
		assistantWithCalls("opening", "c1", "c2"),
		map[string]any{"role": "assistant", "reasoning_content": "first thought", "reasoning": "first alias"},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "structured", "extension": map[string]any{"keep": true}}}, "reasoning_content": "second thought", "reasoning": "second alias"},
		toolResult("c2", "two"), toolResult("c1", "one"),
	}
}

func TestToolHistoryFragmentsPreserveContentAndInput(t *testing.T) {
	input := historyFixture()
	before := cloneToolHistoryValue(input)
	out, changed, err := mergeToolHistoryFragments(input)
	if err != nil || !changed || len(out) != 3 {
		t.Fatalf("repair: changed=%v err=%v count=%d", changed, err, len(out))
	}
	head := out[0].(map[string]any)
	parts := head["content"].([]any)
	if len(parts) != 2 || parts[0].(map[string]any)["text"] != "opening" || parts[1].(map[string]any)["text"] != "structured" {
		t.Fatal("mixed string/array fragments were not preserved in order")
	}
	if head["reasoning_content"] != "first thought\nsecond thought" || head["reasoning"] != "first alias\nsecond alias" {
		t.Fatal("reasoning fields were overwritten or mixed into content")
	}
	if out[1].(map[string]any)["tool_call_id"] != "c2" || out[2].(map[string]any)["tool_call_id"] != "c1" {
		t.Fatal("result order changed")
	}
	if !reflect.DeepEqual(before, input) {
		t.Fatal("repair mutated input")
	}
	if again, changed, err := mergeToolHistoryFragments(out); err != nil || changed || !reflect.DeepEqual(again, out) {
		t.Fatal("repair was not idempotent")
	}
	parts[1].(map[string]any)["extension"].(map[string]any)["keep"] = false
	if !reflect.DeepEqual(before, input) {
		t.Fatal("repaired content aliases the original part maps")
	}
}

func TestToolHistoryFragmentsRejectUnsafeBatchWithoutMutation(t *testing.T) {
	tests := map[string]func([]any) []any{
		"missing result":     func(m []any) []any { return m[:4] },
		"duplicate result":   func(m []any) []any { return append(m, toolResult("c1", "again")) },
		"foreign result":     func(m []any) []any { m[3] = toolResult("foreign", "other"); return m },
		"duplicate call":     func(m []any) []any { m[0] = assistantWithCalls("opening", "c1", "c1"); return m },
		"empty call id":      func(m []any) []any { m[0] = assistantWithCalls("opening", "", "c2"); return m },
		"user boundary":      func(m []any) []any { m[2] = msg("user", "new turn"); return m },
		"developer boundary": func(m []any) []any { m[2] = msg("developer", "new policy"); return m },
		"system boundary":    func(m []any) []any { m[2] = msg("system", "new policy"); return m },
		"new batch":          func(m []any) []any { m[2] = assistantWithCalls("next batch", "c3"); return m },
		"conflicting speaker": func(m []any) []any {
			m[0].(map[string]any)["name"] = "one"
			m[1].(map[string]any)["name"] = "two"
			return m
		},
		"conflicting metadata": func(m []any) []any {
			m[0].(map[string]any)["extension"] = "one"
			m[2].(map[string]any)["extension"] = "two"
			return m
		},
		"conflicting phase": func(m []any) []any {
			m[0].(map[string]any)["phase"] = "commentary"
			m[2].(map[string]any)["phase"] = "other"
			return m
		},
		"final answer": func(m []any) []any { m[2].(map[string]any)["phase"] = "final_answer"; return m },
		"unsupported thinking": func(m []any) []any {
			m[1].(map[string]any)["reasoning"] = map[string]any{"opaque": "must not stringify"}
			return m
		},
		"unsupported content": func(m []any) []any { m[2].(map[string]any)["content"] = map[string]any{"opaque": true}; return m },
		"fragment limit": func(m []any) []any {
			out := []any{m[0]}
			for i := 0; i <= maxToolHistoryFragments; i++ {
				out = append(out, msg("assistant", "fragment"))
			}
			return append(out, m[3:]...)
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			input := change(historyFixture())
			before := cloneToolHistoryValue(input)
			out, changed, err := mergeToolHistoryFragments(input)
			if !errors.Is(err, ErrInvalidToolHistory) || changed || out != nil {
				t.Fatalf("unsafe repair accepted: changed=%v err=%v", changed, err)
			}
			if !reflect.DeepEqual(before, input) {
				t.Fatal("rejected batch was partially mutated")
			}
			if strings.Contains(err.Error(), "must not stringify") {
				t.Fatal("error exposed content")
			}
		})
	}
}

func TestToolHistoryFragmentsKeepValidBoundariesAndStripPhase(t *testing.T) {
	input := []any{msg("assistant", "first"), msg("assistant", "second"), assistantWithCalls("", "c1"), toolResult("c1", "one"), msg("assistant", "after result")}
	if out, changed, err := mergeToolHistoryFragments(input); err != nil || changed || !reflect.DeepEqual(out, input) {
		t.Fatal("valid history or a post-result assistant was changed")
	}
	input[0].(map[string]any)["phase"] = "commentary"
	before := cloneToolHistoryValue(input)
	out := stripToolHistoryPhases(input)
	if _, exists := out[0].(map[string]any)["phase"]; exists || !reflect.DeepEqual(before, input) {
		t.Fatal("phase cleanup leaked upstream or modified input")
	}
}

func TestPrepareBodyRejectsUnrepairableFragmentsBeforeOrphanCleanup(t *testing.T) {
	input := historyFixture()[:4]
	body, err := json.Marshal(map[string]any{"model": "glm-5.3", "messages": input})
	if err != nil {
		t.Fatal(err)
	}
	for _, sanitize := range []bool{false, true} {
		out, err := PrepareBodyOpt(body, sanitize)
		if !errors.Is(err, ErrInvalidToolHistory) || out != nil {
			t.Fatal("unrepairable fragments were silently removed or forwarded")
		}
	}
}

func TestToolHistoryAdjacentCallHeadsPreserveReasoningAndBoundaries(t *testing.T) {
	a, b := assistantWithCalls("", "c1"), assistantWithCalls("", "c2")
	a["reasoning"], b["reasoning"] = "first alias", "second alias"
	merged, changed := mergeAdjacentAssistantCalls([]any{a, b, toolResult("c1", "one"), toolResult("c2", "two")})
	if !changed || len(merged) != 3 || merged[0].(map[string]any)["reasoning"] != "first alias\nsecond alias" {
		t.Fatal("adjacent reasoning aliases were not preserved")
	}
	if _, _, err := mergeToolHistoryFragments(merged); err != nil {
		t.Fatal(err)
	}
	for _, conflict := range []string{"phase", "name", "reasoning"} {
		a, b := assistantWithCalls("", "c1"), assistantWithCalls("", "c2")
		if conflict == "phase" {
			a["phase"] = "final_answer"
		} else if conflict == "name" {
			a["name"], b["name"] = "first", "second"
		} else {
			a["reasoning"] = []any{map[string]any{"opaque": "do not flatten"}}
		}
		messages, changed := mergeAdjacentAssistantCalls([]any{a, b, toolResult("c1", "one"), toolResult("c2", "two")})
		if changed {
			t.Fatalf("%s boundary was erased before validation", conflict)
		}
		if _, _, err := mergeToolHistoryFragments(messages); !errors.Is(err, ErrInvalidToolHistory) {
			t.Fatalf("%s boundary was forwarded as an interrupted batch", conflict)
		}
	}
}

func TestToolHistoryCollectsInterleavedParallelHeadsBeforeResults(t *testing.T) {
	input := []any{
		assistantWithCalls("", "c1"),
		map[string]any{"role": "assistant", "reasoning_content": "thought"},
		assistantWithCalls("progress", "c2"),
		toolResult("c2", "two"), toolResult("c1", "one"),
		assistantWithCalls("next batch", "c3"), toolResult("c3", "three"),
	}
	before := cloneToolHistoryValue(input)
	out, changed, err := mergeToolHistoryFragments(input)
	if err != nil || !changed || len(out) != 5 {
		t.Fatalf("parallel repair: changed=%v err=%v count=%d", changed, err, len(out))
	}
	head := out[0].(map[string]any)
	if len(head["tool_calls"].([]any)) != 2 || head["content"] != "progress" || head["reasoning_content"] != "thought" {
		t.Fatal("parallel fragments were not preserved")
	}
	if !reflect.DeepEqual(out[3:], input[5:]) || !reflect.DeepEqual(before, input) {
		t.Fatal("repair crossed the first result boundary or mutated input")
	}
	for _, duplicate := range []bool{false, true} {
		broken := cloneToolHistoryValue(input[:5]).([]any)
		if duplicate {
			broken[2] = assistantWithCalls("progress", "c1")
		} else {
			broken[2] = assistantWithCalls("progress", "")
		}
		if _, _, err := mergeToolHistoryFragments(broken); !errors.Is(err, ErrInvalidToolHistory) {
			t.Fatal("interleaved head with an invalid call ID was accepted")
		}
	}
}

package upstream

import (
	"errors"
	"fmt"
	"reflect"
)

// ErrInvalidToolHistory identifies a request that cannot be repaired without
// discarding content or crossing a conversation boundary. Messages contain
// fixed structural reasons only, never tool arguments, results or identifiers.
var ErrInvalidToolHistory = errors.New("upstream: invalid tool history")

const maxToolHistoryFragments = 64

// mergeToolHistoryFragments repairs only this bounded shape:
// assistant(calls), assistant(reasoning/text/calls)..., tool(all batch results).
// The entire batch is validated before any replacement is committed. Existing
// adjacent parallel call heads are handled first by mergeAdjacentAssistantCalls.
// Once results begin, another assistant is a new batch and is never pulled back.
func mergeToolHistoryFragments(messages []any) ([]any, bool, error) {
	var out []any
	changed := false
	for i := 0; i < len(messages); i++ {
		head, _ := messages[i].(map[string]any)
		calls, _ := head["tool_calls"].([]any)
		if head["role"] != "assistant" || len(calls) == 0 || i+1 == len(messages) {
			out = append(out, messages[i])
			continue
		}
		next, _ := messages[i+1].(map[string]any)
		if next["role"] != "assistant" {
			out = append(out, messages[i])
			continue
		}
		want := make(map[string]bool, len(calls))
		batchCalls := append([]any(nil), calls...)
		for _, raw := range calls {
			call, _ := raw.(map[string]any)
			id, _ := call["id"].(string)
			if id == "" || want[id] {
				return nil, false, invalidToolHistory("invalid_or_duplicate_call")
			}
			want[id] = true
		}
		end := i + 1
		for end < len(messages) {
			fragment, _ := messages[end].(map[string]any)
			if fragment["role"] != "assistant" {
				break
			}
			if end-i > maxToolHistoryFragments {
				return nil, false, invalidToolHistory("fragment_limit")
			}
			if err := validateToolHistoryFragment(fragment); err != nil {
				return nil, false, err
			}
			fragmentCalls, _ := fragment["tool_calls"].([]any)
			for _, raw := range fragmentCalls {
				call, _ := raw.(map[string]any)
				id, _ := call["id"].(string)
				if id == "" || want[id] {
					return nil, false, invalidToolHistory("invalid_or_duplicate_call")
				}
				want[id] = true
				batchCalls = append(batchCalls, raw)
			}
			end++
		}
		seen := make(map[string]bool, len(want))
		for j := end; j < len(messages); j++ {
			result, _ := messages[j].(map[string]any)
			if result["role"] != "tool" {
				break
			}
			id, _ := result["tool_call_id"].(string)
			if !want[id] || seen[id] {
				return nil, false, invalidToolHistory("unexpected_or_duplicate_result")
			}
			seen[id] = true
		}
		if len(seen) != len(want) {
			return nil, false, invalidToolHistory("incomplete_result_batch")
		}
		merged := cloneToolHistoryValue(head).(map[string]any)
		if err := validateToolHistoryFragment(merged); err != nil {
			return nil, false, err
		}
		if merged["phase"] == "final_answer" {
			return nil, false, invalidToolHistory("final_answer_boundary")
		}
		merged["tool_calls"] = cloneToolHistoryValue(batchCalls)
		for j := i + 1; j < end; j++ {
			fragment := messages[j].(map[string]any)
			if err := validateToolHistoryFragment(fragment); err != nil {
				return nil, false, err
			}
			if fragment["phase"] == "final_answer" {
				return nil, false, invalidToolHistory("final_answer_boundary")
			}
			for key, value := range fragment {
				if key == "tool_calls" {
					continue
				}
				old, exists := merged[key]
				if !exists || old == nil {
					merged[key] = cloneToolHistoryValue(value)
					continue
				}
				if value == nil {
					continue
				}
				if key == "content" || key == "reasoning_content" || key == "reasoning" {
					joined, ok := joinAssistantContent(old, cloneToolHistoryValue(value))
					if !ok {
						return nil, false, invalidToolHistory("unsupported_content_shape")
					}
					merged[key] = joined
				} else if !reflect.DeepEqual(old, value) {
					return nil, false, invalidToolHistory("conflicting_message_metadata")
				}
			}
		}
		out = append(out, merged)
		i = end - 1
		changed = true
	}
	if !changed {
		return messages, false, nil
	}
	return out, true, nil
}

func invalidToolHistory(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidToolHistory, reason)
}

func validateToolHistoryFragment(message map[string]any) error {
	if value := message["content"]; value != nil {
		switch value.(type) {
		case string, []any:
		default:
			return invalidToolHistory("unsupported_content_shape")
		}
	}
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if value := message[key]; value != nil {
			if _, ok := value.(string); !ok {
				return invalidToolHistory("unsupported_reasoning_shape")
			}
		}
	}
	if value := message["tool_calls"]; value != nil {
		if _, ok := value.([]any); !ok {
			return invalidToolHistory("unsupported_call_shape")
		}
	}
	return nil
}

func cloneToolHistoryValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloneToolHistoryValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneToolHistoryValue(item)
		}
		return out
	default:
		return value
	}
}

// phase is useful when deciding whether Responses items belong together, but
// it is not a Chat message field understood by the upstream API.
func stripToolHistoryPhases(messages []any) []any {
	var out []any
	for i, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := msg["phase"]; !exists {
			continue
		}
		if out == nil {
			out = append([]any(nil), messages...)
		}
		copy := make(map[string]any, len(msg))
		for key, value := range msg {
			if key != "phase" {
				copy[key] = value
			}
		}
		out[i] = copy
	}
	if out == nil {
		return messages
	}
	return out
}

package server

import (
	"encoding/json"
	"fmt"
	"strings"
)

func anthropicStop(s string, hasTools bool) (string, error) {
	switch s {
	case "length":
		return "max_tokens", nil
	case "tool_calls", "function_call":
		if !hasTools {
			return "", fmt.Errorf("upstream response ended with %s but has no tool calls", s)
		}
		return "tool_use", nil
	case "content_filter":
		return "refusal", nil
	default:
		// Some compatible upstreams finish successful tool calls with "stop".
		// Keep explicit truncation/refusal above, but report the actual tool use
		// instead of ending the client's tool loop.
		if hasTools {
			return "tool_use", nil
		}
		return "end_turn", nil
	}
}

func anthropicUsage(u map[string]any) map[string]any {
	input, _ := maxUsageCount(u, "prompt_tokens", "input_tokens")
	output, _ := maxUsageCount(u, "completion_tokens", "output_tokens")
	result := map[string]any{"input_tokens": input, "output_tokens": output}
	// Cache misses can include uncached tokens. Only subtract confirmed reads
	// and writes from the Chat total when projecting Messages usage.
	cached, _, created, _ := cacheUsageCounts(u)
	if cached > input {
		cached = input
	}
	if created > input-cached {
		created = input - cached
	}
	result["input_tokens"] = input - cached - created
	result["cache_read_input_tokens"] = cached
	result["cache_creation_input_tokens"] = created
	return result
}

// Validate the whole batch before emitting the first tool. A legacy
// function_call has no ID, but the client needs one for its next tool_result.
type anthropicToolIDs map[string]struct{}

func (ids anthropicToolIDs) validate(id, name, args string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("missing tool call name")
	}
	if raw := strings.TrimSpace(args); !strings.HasPrefix(raw, "{") || !json.Valid([]byte(raw)) {
		return "", fmt.Errorf("invalid tool call arguments")
	}
	if strings.TrimSpace(id) == "" {
		id = "toolu_" + strings.TrimPrefix(newResponseID(), "resp_")
	}
	if _, exists := ids[id]; exists {
		return "", fmt.Errorf("duplicate tool call id")
	}
	ids[id] = struct{}{}
	return id, nil
}

func anthropicResponse(chat map[string]any, model string) (map[string]any, error) {
	choices, ok := chat["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil, fmt.Errorf("upstream response has no choice")
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid upstream choice")
	}
	msg, _ := choice["message"].(map[string]any)
	blocks := []any{}
	hasTools := false
	if text, ok := msg["content"].(string); ok && text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	if calls := aggregateToolCalls(msg); len(calls) > 0 {
		hasTools = true
		ids := make(anthropicToolIDs, len(calls))
		for _, raw := range calls {
			c, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid tool call")
			}
			fn, _ := c["function"].(map[string]any)
			args, _ := fn["arguments"].(string)
			id, _ := c["id"].(string)
			name, _ := fn["name"].(string)
			id, err := ids.validate(id, name, args)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": id, "name": name, "input": json.RawMessage(args)})
		}
	}
	id, _ := chat["id"].(string)
	if id == "" {
		id = newResponseID()
	}
	finish, _ := choice["finish_reason"].(string)
	stopReason, err := anthropicStop(finish, hasTools)
	if err != nil {
		return nil, err
	}
	usage, _ := chat["usage"].(map[string]any)
	return map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": blocks, "stop_reason": stopReason, "stop_sequence": nil, "usage": anthropicUsage(usage)}, nil
}

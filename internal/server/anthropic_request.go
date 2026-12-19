package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/upstream"
)

func decodeAnthropicJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

func anthropicToChat(data []byte) ([]byte, bool, string, error) {
	return anthropicToChatWithPolicy(data, true)
}

func anthropicToChatWithPolicy(data []byte, allowStrictDowngrade bool) ([]byte, bool, string, error) {
	doc, stream, model, err := anthropicChatDocument(data, allowStrictDowngrade, provider.BuiltinRegistry())
	if err != nil {
		return nil, false, "", err
	}
	b, err := json.Marshal(doc)
	return b, stream, model, err
}

// Keep numbers in input_schema exact until the provider serializes the request.
func anthropicChatDocument(data []byte, allowStrictDowngrade bool, registry *provider.Registry) (map[string]any, bool, string, error) {
	var in map[string]any
	if decodeAnthropicJSON(data, &in) != nil || in == nil {
		return nil, false, "", fmt.Errorf("request body must be a JSON object")
	}
	model, ok := in["model"].(string)
	if !ok || model == "" {
		return nil, false, "", fmt.Errorf("model is required")
	}
	value, ok := numberFloat(in["max_tokens"])
	_, isNumber := in["max_tokens"].(json.Number)
	n := int(value)
	if !ok || !isNumber || value != float64(n) || n <= 0 {
		return nil, false, "", fmt.Errorf("max_tokens must be a positive integer")
	}
	rawMessages, ok := in["messages"].([]any)
	if !ok || len(rawMessages) == 0 {
		return nil, false, "", fmt.Errorf("messages must be a nonempty array")
	}
	out := map[string]any{"model": model, "max_tokens": n}
	stream, streamOK := in["stream"].(bool)
	if _, present := in["stream"]; present && !streamOK {
		return nil, false, "", fmt.Errorf("stream must be a boolean")
	}
	out["stream"] = stream
	if stream {
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	for _, k := range []string{"temperature", "top_p"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	if v, ok := in["stop_sequences"]; ok {
		out["stop"] = v
	}
	if meta, ok := in["metadata"].(map[string]any); ok {
		out["metadata"] = meta
	}
	route, _, _ := registry.Resolve(model)
	if err := addAnthropicReasoning(in, out, route); err != nil {
		return nil, false, "", err
	}
	system, hasSystem := in["system"]
	messages, err := anthropicMessagesToChat(rawMessages, system, hasSystem)
	if err != nil {
		return nil, false, "", err
	}
	out["messages"] = messages
	if err := addAnthropicTools(in, out, allowStrictDowngrade); err != nil {
		return nil, false, "", err
	}
	// WorkBuddy encodes both named tools and modes as strings. Never
	// silently turn a forced call into an unrestricted choice.
	if route.Provider == provider.WorkBuddy {
		if choice, ok := in["tool_choice"].(map[string]any); ok && choice["type"] == "tool" {
			name, _ := choice["name"].(string)
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "auto", "required", "none":
				return nil, false, "", fmt.Errorf("tool_choice.name conflicts with a WorkBuddy selection mode")
			}
		}
	}
	return out, stream, model, nil
}

func addAnthropicReasoning(in, out map[string]any, route provider.Model) error {
	think, ok := in["thinking"].(map[string]any)
	if _, present := in["thinking"]; present && !ok {
		return fmt.Errorf("thinking must be an object")
	}
	if typ, _ := think["type"].(string); typ == "enabled" {
		if budget, ok := numberInt(think["budget_tokens"]); ok {
			effort := "high"
			if budget <= 1024 {
				effort = "low"
			} else if budget <= 4096 {
				effort = "medium"
			}
			out["reasoning_effort"] = effort
		}
	}
	if config, ok := in["output_config"].(map[string]any); ok {
		if config["format"] != nil {
			return fmt.Errorf("output_config.format is not supported")
		}
		if e, ok := config["effort"].(string); ok {
			out["reasoning_effort"] = e
		}
	}
	if think["type"] == "disabled" {
		if route.Provider == provider.WorkBuddy && strings.HasPrefix(strings.ToLower(upstream.NormalizeModelID(route.Native)), "deepseek") {
			out["thinking"] = map[string]any{"type": "disabled"}
			// PrepareChatBody adds a reasoning summary when an effort is present.
			delete(out, "reasoning_effort")
		}
	}
	return nil
}

func anthropicMessagesToChat(rawMessages []any, system any, hasSystem bool) ([]any, error) {
	messages := make([]any, 0, len(rawMessages))
	if hasSystem {
		parts, err := anthropicParts(system, false)
		if err != nil {
			return nil, fmt.Errorf("system: %w", err)
		}
		messages = append(messages, map[string]any{"role": "system", "content": parts})
	}
	// A system instruction must stay in its original position. An unfinished
	// tool exchange would require moving it or producing invalid Chat history.
	var pending map[string]struct{}
	for i, raw := range rawMessages {
		msg, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("messages[%d] must be an object", i)
		}
		role, _ := msg["role"].(string)
		if role != "system" && role != "user" && role != "assistant" {
			return nil, fmt.Errorf("unsupported message role %q", role)
		}
		if role == "system" {
			if len(pending) != 0 {
				return nil, fmt.Errorf("messages[%d]: system message interrupts a tool call and its results", i)
			}
			parts, err := anthropicParts(msg["content"], false)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: %w", i, err)
			}
			messages = append(messages, map[string]any{"role": role, "content": parts})
			continue
		}
		converted, err := anthropicMessage(role, msg["content"])
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		for _, item := range converted {
			message := item.(map[string]any)
			if message["role"] == "tool" {
				delete(pending, message["tool_call_id"].(string))
				continue
			}
			if calls, ok := message["tool_calls"].([]any); ok {
				if pending == nil {
					pending = make(map[string]struct{}, len(calls))
				}
				for _, rawCall := range calls {
					pending[rawCall.(map[string]any)["id"].(string)] = struct{}{}
				}
			}
		}
		messages = append(messages, converted...)
	}
	return messages, nil
}

func addAnthropicTools(in, out map[string]any, allowStrictDowngrade bool) error {
	names := map[string]struct{}{}
	if rawTools, present := in["tools"]; present {
		tools, ok := rawTools.([]any)
		if !ok {
			return fmt.Errorf("tools must be an array")
		}
		converted := make([]any, 0, len(tools))
		for i, raw := range tools {
			t, ok := raw.(map[string]any)
			if !ok {
				return fmt.Errorf("tools[%d] must be an object", i)
			}
			if rawType, present := t["type"]; present {
				typ, ok := rawType.(string)
				if !ok {
					return fmt.Errorf("tools[%d].type must be a string", i)
				}
				if typ != "custom" {
					return fmt.Errorf("server tool %q is not supported", typ)
				}
			}
			if rawStrict, present := t["strict"]; present {
				strict, ok := rawStrict.(bool)
				if !ok {
					return fmt.Errorf("tools[%d].strict must be a boolean", i)
				}
				if strict && !allowStrictDowngrade {
					return fmt.Errorf("strict tool use is not supported; anthropic_strict_downgrade is disabled")
				}
			}
			name, _ := t["name"].(string)
			schema, ok := t["input_schema"].(map[string]any)
			if strings.TrimSpace(name) == "" || !ok {
				return fmt.Errorf("tools[%d] requires name and an input_schema object", i)
			}
			if _, duplicate := names[name]; duplicate {
				return fmt.Errorf("tools[%d].name is duplicated", i)
			}
			names[name] = struct{}{}
			fn := map[string]any{"name": name, "parameters": schema}
			if rawDescription, present := t["description"]; present {
				description, ok := rawDescription.(string)
				if !ok {
					return fmt.Errorf("tools[%d].description must be a string", i)
				}
				fn["description"] = description
			}
			converted = append(converted, map[string]any{"type": "function", "function": fn})
		}
		out["tools"] = converted
	}
	if rawChoice, present := in["tool_choice"]; present {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			return fmt.Errorf("tool_choice must be an object")
		}
		typ, _ := choice["type"].(string)
		if _, present := choice["name"]; present && typ != "tool" {
			return fmt.Errorf("tool_choice.name requires type tool")
		}
		switch typ {
		case "auto":
			out["tool_choice"] = "auto"
		case "any":
			if len(names) == 0 {
				return fmt.Errorf("tool_choice type any requires at least one tool")
			}
			out["tool_choice"] = "required"
		case "none":
			out["tool_choice"] = "none"
		case "tool":
			name, ok := choice["name"].(string)
			if !ok || strings.TrimSpace(name) == "" {
				return fmt.Errorf("tool_choice.name is required")
			}
			if _, exists := names[name]; !exists {
				return fmt.Errorf("tool_choice.name must match a declared tool")
			}
			out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": name}}
		default:
			return fmt.Errorf("unsupported tool_choice.type")
		}
		if rawDisable, present := choice["disable_parallel_tool_use"]; present {
			disable, ok := rawDisable.(bool)
			if !ok {
				return fmt.Errorf("tool_choice.disable_parallel_tool_use must be a boolean")
			}
			if disable {
				out["parallel_tool_calls"] = false
			}
		}
	}
	return nil
}

// anthropicParts preserves the order of text and image blocks.
func anthropicParts(content any, allowImages bool) (any, error) {
	if s, ok := content.(string); ok {
		return s, nil
	}
	blocks, ok := content.([]any)
	if !ok {
		return nil, fmt.Errorf("content must be text or an array")
	}
	parts := []any{}
	for _, raw := range blocks {
		b, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid content block")
		}
		switch b["type"] {
		case "text":
			text, ok := b["text"].(string)
			if !ok {
				return nil, fmt.Errorf("invalid text block")
			}
			parts = append(parts, map[string]any{"type": "text", "text": text})
		case "image":
			if !allowImages {
				return nil, fmt.Errorf("only text blocks are supported in system content")
			}
			src, ok := b["source"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid image source")
			}
			url, _ := src["url"].(string)
			if src["type"] == "base64" {
				media, _ := src["media_type"].(string)
				data, _ := src["data"].(string)
				if !strings.HasPrefix(media, "image/") || data == "" {
					return nil, fmt.Errorf("invalid base64 image")
				}
				if _, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))); err != nil {
					return nil, fmt.Errorf("invalid base64 image")
				}
				url = "data:" + media + ";base64," + data
			} else if src["type"] != "url" {
				return nil, fmt.Errorf("unsupported image source")
			}
			if url == "" {
				return nil, fmt.Errorf("missing image URL")
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		default:
			return nil, fmt.Errorf("unsupported content block %v", b["type"])
		}
	}
	return parts, nil
}

func anthropicMessage(role string, content any) ([]any, error) {
	if s, ok := content.(string); ok {
		return []any{map[string]any{"role": role, "content": s}}, nil
	}
	blocks, ok := content.([]any)
	if !ok {
		return nil, fmt.Errorf("message content must be text or an array")
	}
	parts := []any{}
	calls := []any{}
	results := []any{}
	for _, raw := range blocks {
		b, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid content block")
		}
		switch b["type"] {
		case "text", "image":
			p, err := anthropicParts([]any{b}, true)
			if err != nil {
				return nil, err
			}
			parts = append(parts, p.([]any)...)
		case "tool_use":
			if role != "assistant" {
				return nil, fmt.Errorf("tool_use requires assistant role")
			}
			id, _ := b["id"].(string)
			name, _ := b["name"].(string)
			input, ok := b["input"].(map[string]any)
			if id == "" || name == "" || !ok {
				return nil, fmt.Errorf("invalid tool_use")
			}
			args, _ := json.Marshal(input)
			calls = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(args)}})
		case "tool_result":
			if role != "user" {
				return nil, fmt.Errorf("tool_result requires user role")
			}
			id, _ := b["tool_use_id"].(string)
			if id == "" {
				return nil, fmt.Errorf("tool_result requires tool_use_id")
			}
			result := b["content"]
			if result == nil {
				result = ""
			}
			if _, ok := result.(string); !ok {
				p, err := anthropicParts(result, true)
				if err != nil {
					return nil, err
				}
				result = p
			}
			// Chat has no is_error field. Preserve the distinction in the result
			// text rather than silently presenting an error as a success.
			failed, isBool := b["is_error"].(bool)
			if _, present := b["is_error"]; present && !isBool {
				return nil, fmt.Errorf("tool_result.is_error must be a boolean")
			}
			if failed {
				switch v := result.(type) {
				case string:
					result = "Tool error: " + v
				case []any:
					result = append([]any{map[string]any{"type": "text", "text": "Tool error:"}}, v...)
				}
			}
			results = append(results, map[string]any{"role": "tool", "tool_call_id": id, "content": result})
		case "thinking", "redacted_thinking": // Provider-specific signed reasoning cannot be replayed as OpenAI reasoning.
		default:
			return nil, fmt.Errorf("unsupported content block %v", b["type"])
		}
	}
	out := results
	if len(parts) > 0 || len(calls) > 0 {
		m := map[string]any{"role": role}
		if len(parts) > 0 {
			m["content"] = parts
		} else {
			m["content"] = nil
		}
		if len(calls) > 0 {
			m["tool_calls"] = calls
		}
		out = append(out, m)
	}
	return out, nil
}

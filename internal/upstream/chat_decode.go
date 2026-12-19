package upstream

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Bound map overhead as well as string payloads, including empty indexed frames.
const maxChatSemanticIndexes = 4096

var errConflictingToolSnapshot = errors.New("sse: conflicting tool call snapshot")

// chatDecoder owns the common wire boundary. Each data line remains one frame,
// including a final unterminated line. Reading never runs ahead in a goroutine.
type chatDecoder struct{ reader *bufio.Reader }
type chatLine struct {
	event          ChatEvent
	valid, data    bool
	payload, other string
	err            error
}

func newChatDecoder(r io.Reader) *chatDecoder { return &chatDecoder{reader: bufio.NewReader(r)} }
func (d *chatDecoder) next() chatLine {
	line, err := readBoundedLine(d.reader, maxSSELineBytes)
	out := chatLine{err: err}
	trimmed := strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(trimmed, "data:") {
		if trimmed != "" {
			out.other = line
		}
		return out
	}
	out.data = true
	out.payload = strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if out.payload == "[DONE]" {
		out.valid, out.event.Kind = true, ChatEnd
		return out
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(out.payload), &frame); err != nil {
		var badNumber *json.UnmarshalTypeError
		if !errors.As(err, &badNumber) || !strings.HasPrefix(badNumber.Value, "number ") {
			return out
		}
		// A syntactically valid but overflowing counter must not hide a
		// text delta, a business error or the rest of the usage snapshot.
		frame = nil
		dec := json.NewDecoder(strings.NewReader(out.payload))
		dec.UseNumber()
		if dec.Decode(&frame) != nil {
			return out
		}
		for key, value := range frame {
			v, ok := normalizeFrameNumbers(value, key == "usage")
			if !ok {
				frame = map[string]any{"error": map[string]any{"type": "upstream_error", "message": "invalid numeric value in upstream frame"}}
				break
			}
			frame[key] = v
		}
	}
	out.valid = true
	out.event = ChatEvent{Kind: ChatFrame, Frame: frame}
	if rawErr, failed := sseError(frame, []byte(out.payload)); failed {
		out.event.Kind = ChatFailure
		if frame["error"] == nil {
			frame = map[string]any{"error": rawErr}
		}
		out.event.Frame = frame
	}
	return out
}

// Slow path only for numeric overflow. Preserve the usual float64 shape.
// Ignore out-of-range usage values, but never silently rewrite indices.
func normalizeFrameNumbers(value any, optional bool) (any, bool) {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return nil, optional
		}
		return f, true
	case map[string]any:
		for k, x := range v {
			field, ok := normalizeFrameNumbers(x, optional)
			if !ok {
				return nil, false
			}
			v[k] = field
		}
	case []any:
		for i, x := range v {
			field, ok := normalizeFrameNumbers(x, optional)
			if !ok {
				return nil, false
			}
			v[i] = field
		}
	}
	return value, true
}

// chatSemantic is shared by streaming and aggregation. Protocol encoders choose
// their own item order and EOF policy, but cannot reinterpret snapshots, tool
// fragments, refusal fallback, usage merging or the common content budget.
type chatSemantic struct {
	id, streamID, model, streamModel, role, finish string
	created                                        int64
	content, reasoning, refusal                    strings.Builder
	usage, identifiers                             map[string]any
	toolCalls                                      map[int]map[string]any
	toolArgs                                       map[int]*strings.Builder
	collectUsage                                   bool
	toolOrder                                      []int
	validEvents, accumulated                       int
	metadataBytes, indexSlots                      int
	finished, frameFinished                        bool
	seen                                           map[int]map[string]*strings.Builder
	toolCursors                                    map[toolPosition]*toolCursor
	toolIDs                                        map[choiceToolID]struct{}
	tools                                          []any
	declared                                       []string
}

func newChatSemantic(tools []any) *chatSemantic {
	return &chatSemantic{tools: tools, collectUsage: true, toolArgs: map[int]*strings.Builder{}, role: "assistant", finish: "stop", identifiers: map[string]any{}, toolCalls: map[int]map[string]any{}, seen: map[int]map[string]*strings.Builder{}}
}
func (s *chatSemantic) reserveIndex() error {
	if s.indexSlots >= maxChatSemanticIndexes {
		return errAccumulatedTooLarge
	}
	s.indexSlots++
	return nil
}
func (s *chatSemantic) reserveMetadata(delta int) error {
	if s.metadataBytes+delta > maxAccumulatedBytes {
		return errAccumulatedTooLarge
	}
	s.metadataBytes += delta
	return nil
}
func chatIndex(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

// A complete message is a snapshot of earlier deltas. Only its unseen suffix
// becomes a delta. Conflicting snapshots cannot retract already delivered text.
func snapshotSuffix(previous, snapshot string) string {
	if strings.HasPrefix(snapshot, previous) {
		return snapshot[len(previous):]
	}
	return ""
}
func (s *chatSemantic) normalize(obj map[string]any, fallbackID string) (map[string]any, error) {
	copyResponseIDFields(s.identifiers, obj)
	if s.id == "" {
		s.id = ResponseID(obj)
	}
	if s.created == 0 {
		s.created = int64(chatIndex(obj["created"]))
	}
	copyObj := make(map[string]any, len(obj))
	for k, v := range obj {
		copyObj[k] = v
	}
	rawChoices, _ := obj["choices"].([]any)
	choices := make([]any, 0, len(rawChoices))
	for _, raw := range rawChoices {
		c, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		copy := make(map[string]any, len(c))
		for k, v := range c {
			if k != "message" {
				copy[k] = v
			}
		}
		choices = append(choices, copy)
	}
	if rawChoices != nil {
		copyObj["choices"] = choices
	}
	if s.streamID != "" {
		fallbackID = s.streamID
	}
	out := normalizeFrameWithID(copyObj, fallbackID)
	normalized, _ := out["choices"].([]any)
	position := 0
	for _, raw := range rawChoices {
		original, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		c := normalized[position].(map[string]any)
		position++
		idx := chatIndex(c["index"])
		cursor := s.seen[idx]
		if cursor == nil {
			if err := s.reserveIndex(); err != nil {
				return nil, err
			}
			cursor = map[string]*strings.Builder{}
			s.seen[idx] = cursor
		}
		get := func(key string) *strings.Builder {
			if cursor[key] == nil {
				cursor[key] = &strings.Builder{}
			}
			return cursor[key]
		}
		delta := c["delta"].(map[string]any)
		message, _ := original["message"].(map[string]any)
		for _, field := range []string{"content", "reasoning_content", "refusal"} {
			text := contentText(delta[field])
			if snapshot := contentText(message[field]); snapshot != "" {
				text += snapshotSuffix(get(field).String()+text, snapshot)
			}
			if text != "" {
				delta[field] = text
				get(field).WriteString(text)
			}
		}
		if _, exists := delta["role"]; !exists {
			if role, _ := message["role"].(string); role != "" {
				delta["role"] = role
			}
		}
		calls, _ := delta["tool_calls"].([]any)
		owned := make([]any, 0, len(calls))
		for _, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				continue
			}
			part, err := s.normalizeTool(idx, call, false)
			if err != nil {
				return nil, err
			}
			owned = append(owned, part)
		}
		for _, rawCall := range normalizedToolCalls(message) {
			part, err := s.normalizeTool(idx, rawCall.(map[string]any), true)
			if err != nil {
				return nil, err
			}
			owned = append(owned, part)
		}
		if len(owned) > 0 {
			delta["tool_calls"] = owned
		}
	}
	return out, nil
}
func (s *chatSemantic) add(sb *strings.Builder, text string) error {
	if s.accumulated+len(text) > maxAccumulatedBytes {
		return errAccumulatedTooLarge
	}
	sb.WriteString(text)
	s.accumulated += len(text)
	return nil
}
func (s *chatSemantic) observe(frame map[string]any) error {
	s.validEvents++
	s.frameFinished = false
	if id := ResponseID(frame); id != "" {
		s.streamID = id
	}
	if model, _ := frame["model"].(string); model != "" {
		s.streamModel = model
		if s.model == "" {
			s.model = model
		}
	}
	if usage, ok := frame["usage"].(map[string]any); ok && s.collectUsage {
		s.usage = MergeUsage(s.usage, usage)
	}
	choices, _ := frame["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		if reason, _ := choice["finish_reason"].(string); reason != "" {
			s.finish, s.finished, s.frameFinished = reason, true, true
		}
		delta, _ := choice["delta"].(map[string]any)
		if role, _ := delta["role"].(string); role != "" {
			s.role = role
		}
		for _, field := range []struct {
			name string
			dst  *strings.Builder
		}{
			{"content", &s.content}, {"reasoning_content", &s.reasoning}, {"refusal", &s.refusal},
		} {
			if err := s.add(field.dst, contentText(delta[field.name])); err != nil {
				return err
			}
		}
		calls, _ := delta["tool_calls"].([]any)
		choiceIndex := chatIndex(choice["index"])
		for _, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				continue
			}
			idx := chatIndex(call["index"])
			merged := s.toolCalls[idx]
			if merged == nil {
				merged = map[string]any{"index": idx}
				s.toolCalls[idx] = merged
				s.toolArgs[idx] = &strings.Builder{}
				s.toolOrder = append(s.toolOrder, idx)
			}
			fn, _ := call["function"].(map[string]any)
			args, _ := fn["arguments"].(string)
			if s.accumulated+len(args) > maxAccumulatedBytes {
				return errAccumulatedTooLarge
			}
			s.accumulated += len(args)
			var name string
			if fragment, _ := fn["name"].(string); fragment != "" {
				name = s.toolCursors[toolPosition{choiceIndex, idx}].name.String()
			}
			mergeToolCallDelta(merged, call, name, s.toolArgs[idx])
		}
	}
	return nil
}
func (s *chatSemantic) toolsValid() bool {
	for _, call := range s.toolCalls {
		fn, _ := call["function"].(map[string]any)
		args, _ := fn["arguments"].(string)
		if !json.Valid([]byte(args)) {
			return false
		}
	}
	return len(s.toolCalls) > 0
}
func (s *chatSemantic) fallbackText() string {
	if s.content.Len() > 0 || len(s.toolCalls) > 0 {
		return ""
	}
	text := strings.TrimSpace(s.refusal.String())
	if text == "" {
		text = strings.TrimSpace(s.reasoning.String())
	}
	return text
}
func (s *chatSemantic) aggregate(fallbackID string, gotDone bool) (map[string]any, error) {
	if s.validEvents == 0 {
		return nil, fmt.Errorf("upstream stream contained no valid data events")
	}
	if len(s.toolCalls) > 0 && (!s.finished || !s.toolsValid()) {
		return nil, fmt.Errorf("upstream stream contained a truncated tool call")
	}
	if !s.finished && !gotDone {
		return nil, fmt.Errorf("upstream stream ended before completion")
	}
	text := s.content.String()
	if text == "" && len(s.toolCalls) == 0 {
		text = s.fallbackText()
		if text == "" {
			return nil, fmt.Errorf("upstream completed response contained no content")
		}
	}
	id := s.id
	if id == "" {
		id = fallbackID
	}
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	created := s.created
	if created == 0 {
		created = time.Now().Unix()
	}
	message := map[string]any{"role": s.role, "content": text}
	if s.reasoning.Len() > 0 {
		message["reasoning_content"] = s.reasoning.String()
	}
	if s.refusal.Len() > 0 {
		message["refusal"] = s.refusal.String()
	}
	if len(s.toolCalls) > 0 {
		sortInts(s.toolOrder)
		calls := make([]map[string]any, 0, len(s.toolOrder))
		for _, idx := range s.toolOrder {
			calls = append(calls, s.toolCalls[idx])
		}
		message["tool_calls"] = calls
	}
	response := map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": s.model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": s.finish}},
	}
	copyResponseIDFields(response, s.identifiers)
	response["id"] = id
	if s.usage != nil {
		response["usage"] = s.usage
	}
	return response, nil
}

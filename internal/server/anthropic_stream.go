package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/upstream"
)

// Tool arguments are buffered per upstream index until completion. This keeps
// interleaved parallel calls separate and emits valid Anthropic block lifetimes.
type anthropicCall struct {
	id               string
	name, args       strings.Builder
	badObservedIndex bool
}

type anthropicStream struct {
	mu                              sync.Mutex
	heartbeatErr                    error
	dst                             http.ResponseWriter
	workBuddy                       *workBuddyOutput
	header                          http.Header
	status                          int
	buf                             bytes.Buffer
	errorBody                       bytes.Buffer
	model, id, reason               string
	usage                           map[string]any
	started, textOpen, done, failed bool
	finished                        bool
	index                           int
	calls                           map[int]*anthropicCall
}

func newAnthropicStream(w http.ResponseWriter, model string) *anthropicStream {
	return &anthropicStream{dst: w, header: make(http.Header), model: model, calls: map[int]*anthropicCall{}}
}

func (s *anthropicStream) Header() http.Header { return s.header }

func (s *anthropicStream) WriteHeader(code int) { s.status = code }

func (s *anthropicStream) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flush()
}

func (s *anthropicStream) flush() {
	if f, ok := s.dst.(http.Flusher); ok && s.started {
		f.Flush()
	}
}

func (s *anthropicStream) emit(typ string, value map[string]any) error {
	return s.emitObserved(typ, value, workBuddyOutputEvent{})
}

func (s *anthropicStream) emitObserved(typ string, value map[string]any, event workBuddyOutputEvent) error {
	value["type"] = typ
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	n, err := fmt.Fprintf(s.dst, "event: %s\ndata: %s\n\n", typ, b)
	if s.workBuddy != nil && s.started {
		s.workBuddy.afterEvent(s.dst, event, n, len("event: \ndata: \n\n")+len(typ)+len(b), err)
	} else if err == nil {
		s.flush()
	}
	if err != nil {
		s.failed = true
	}
	return err
}

func (s *anthropicStream) start() error {
	if s.started {
		return nil
	}
	s.started = true
	copyAnthropicHeaders(s.dst.Header(), s.header)
	if s.id == "" {
		s.id = newResponseID()
	}
	s.dst.Header().Set("Content-Type", "text/event-stream")
	s.dst.Header().Set("Cache-Control", "no-cache")
	s.dst.Header().Set("X-Accel-Buffering", "no")
	return s.emit("message_start", map[string]any{"message": map[string]any{"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0}}})
}

func (s *anthropicStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heartbeatErr != nil {
		return 0, s.heartbeatErr
	}
	if s.status >= 400 {
		return s.errorBody.Write(p)
	}
	s.buf.Write(p)
	for {
		data := s.buf.Bytes()
		i := bytes.Index(data, []byte("\n\n"))
		if i < 0 {
			break
		}
		frame := string(data[:i])
		s.buf.Next(i + 2)
		for _, line := range strings.Split(frame, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			event := upstream.ChatEvent{Kind: upstream.ChatFrame}
			if payload == "[DONE]" {
				event.Kind = upstream.ChatEnd
			} else {
				if json.Unmarshal([]byte(payload), &event.Frame) != nil {
					continue
				}
				if event.Frame["error"] != nil {
					event.Kind = upstream.ChatFailure
				}
			}
			if err := s.writeChatEvent(event); err != nil {
				return 0, err
			}
		}
	}
	return len(p), nil
}

func (s *anthropicStream) WriteChatEvent(event upstream.ChatEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heartbeatErr != nil {
		return s.heartbeatErr
	}
	return s.writeChatEvent(event)
}

func (s *anthropicStream) writeChatEvent(event upstream.ChatEvent) error {
	if event.Kind == upstream.ChatEnd {
		if s.workBuddy != nil {
			s.workBuddy.noteChatEnd(event.Synthesized)
		}
		s.done = true
		return nil
	}
	if s.failed || s.done || s.finished {
		return nil
	}
	chunk := event.Frame
	if e, ok := chunk["error"]; ok {
		if err := s.start(); err != nil {
			return err
		}
		s.failed = true
		msg := "upstream stream error"
		if m, ok := e.(map[string]any); ok {
			if v, ok := m["message"].(string); ok {
				msg = v
			}
		}
		if err := s.emitError(msg); err != nil {
			return err
		}
		return nil
	}
	if s.failed {
		return nil
	}
	if id, ok := chunk["id"].(string); ok && s.id == "" {
		s.id = id
	}
	if u, ok := chunk["usage"].(map[string]any); ok {
		s.usage = upstream.MergeUsage(s.usage, u)
	}
	if err := s.start(); err != nil {
		return err
	}
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return nil
	}
	c, _ := choices[0].(map[string]any)
	if f, ok := c["finish_reason"].(string); ok && f != "" {
		s.workBuddy.noteChatFinish(f)
		s.reason = f
	}
	d, _ := c["delta"].(map[string]any)
	if text, ok := d["content"].(string); ok && text != "" {
		if !s.textOpen {
			s.textOpen = true
			if err := s.emit("content_block_start", map[string]any{"index": s.index, "content_block": map[string]any{"type": "text", "text": ""}}); err != nil {
				return err
			}
		}
		var observed workBuddyOutputEvent
		if s.workBuddy.awaitingFirst() && strings.TrimSpace(text) != "" {
			observed.kind = "text"
		}
		if err := s.emitObserved("content_block_delta", map[string]any{"index": s.index, "delta": map[string]any{"type": "text_delta", "text": text}}, observed); err != nil {
			return err
		}
	}
	if calls, ok := d["tool_calls"].([]any); ok {
		for _, raw := range calls {
			call, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			idx, _ := numberInt(call["index"])
			c := s.calls[idx]
			if c == nil {
				c = &anthropicCall{}
				s.calls[idx] = c
			}
			if s.workBuddy != nil {
				_, valid := workBuddyToolIndex(call["index"])
				c.badObservedIndex = c.badObservedIndex || !valid
			}
			if id, ok := call["id"].(string); ok && id != "" {
				c.id = id
			}
			fn, _ := call["function"].(map[string]any)
			if name, ok := fn["name"].(string); ok {
				c.name.WriteString(name)
			}
			if args, ok := fn["arguments"].(string); ok {
				c.args.WriteString(args)
			}
		}
	}
	return nil
}

func (s *anthropicStream) finish() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return !s.failed
	}
	s.finished = true
	if s.status >= 400 {
		s.failed = true
		copyAnthropicHeaders(s.dst.Header(), s.header)
		anthropicChatError(s.dst, s.status, s.errorBody.Bytes())
		return false
	}
	if s.failed {
		return false
	}
	if !s.done || s.reason == "" {
		s.failed = true
		if !s.started {
			anthropicError(s.dst, 502, "api_error", "upstream stream interrupted")
		} else {
			_ = s.emitError("upstream stream interrupted")
		}
		return false
	}
	if err := s.start(); err != nil {
		return false
	}
	if s.textOpen {
		if s.emit("content_block_stop", map[string]any{"index": s.index}) != nil {
			return false
		}
		s.index++
	}
	stopReason, err := anthropicStop(s.reason, len(s.calls) > 0)
	if err != nil {
		s.failed = true
		_ = s.emitError(err.Error())
		return false
	}
	keys := make([]int, 0, len(s.calls))
	for k := range s.calls {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	ids := make(anthropicToolIDs, len(keys))
	for _, k := range keys {
		c := s.calls[k]
		var err error
		c.id, err = ids.validate(c.id, c.name.String(), c.args.String())
		if err != nil {
			s.failed = true
			_ = s.emitError("invalid upstream tool call")
			return false
		}
	}
	for _, k := range keys {
		c := s.calls[k]
		var event workBuddyOutputEvent
		var observedAt time.Duration
		if s.workBuddy != nil && !c.badObservedIndex && workBuddyToolID(c.id) && workBuddyToolName(c.name.String()) {
			event.toolAt = &observedAt
		}
		if s.emitObserved("content_block_start", map[string]any{"index": s.index, "content_block": map[string]any{"type": "tool_use", "id": c.id, "name": c.name.String(), "input": map[string]any{}}}, event) != nil {
			return false
		}
		if s.emit("content_block_delta", map[string]any{"index": s.index, "delta": map[string]any{"type": "input_json_delta", "partial_json": c.args.String()}}) != nil {
			return false
		}
		if s.emit("content_block_stop", map[string]any{"index": s.index}) != nil {
			return false
		}
		if s.workBuddy != nil {
			s.workBuddy.badTools = s.workBuddy.badTools || observedAt == 0
			s.workBuddy.confirmTool(observedAt)
		}
		s.index++
	}
	if s.emit("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil}, "usage": anthropicUsage(s.usage)}) != nil {
		return false
	}
	terminal := "completed"
	if stopReason == "max_tokens" {
		terminal = "incomplete"
	}
	return s.emitObserved("message_stop", map[string]any{}, workBuddyOutputEvent{terminal: terminal}) == nil
}

func (s *anthropicStream) emitError(msg string) error {
	return s.emitObserved("error", map[string]any{"error": map[string]any{"type": "api_error", "message": msg}}, workBuddyOutputEvent{terminal: "failed"})
}

// Ping while reasoning or buffered tool arguments produce no visible blocks.
// Serialize writes with conversion and join the goroutine before finishing.
func (s *anthropicStream) heartbeat(ctx context.Context, interval time.Duration) func() {
	stop, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				s.mu.Lock()
				if s.started && !s.done && !s.failed {
					if err := s.emit("ping", map[string]any{}); err != nil {
						s.heartbeatErr, s.failed = err, true
					}
				}
				s.mu.Unlock()
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop) }); <-exited }
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"

	"workbuddy2api/internal/upstream"
)

type workBuddyOutputKey struct{}

type workBuddyOutput struct {
	start           time.Time
	protocol, model string
	active          bool
	stat            *chatStat
	first           time.Duration
	firstKind       string
	successCallback func(time.Duration)
	terminal        string
	sourceFinish    string
	upstreamDone    string
	writeFailed     bool
	requiresTool    bool
	validTool       bool
	badTools        bool
}

type workBuddyOutputEvent struct {
	kind, terminal string
	toolAt         *time.Duration
}

func workBuddyOutputProtocol(r *http.Request) string {
	if r.Method != http.MethodPost {
		return ""
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/chat/completions":
		return "chat"
	case "/v1/responses", "/responses":
		return "responses"
	case "/v1/messages":
		return "messages"
	}
	return ""
}

func withWorkBuddyOutput(r *http.Request, protocol string) (*http.Request, *workBuddyOutput) {
	o := &workBuddyOutput{start: time.Now(), protocol: protocol}
	return r.WithContext(context.WithValue(r.Context(), workBuddyOutputKey{}, o)), o
}

func observeWorkBuddyOutput(r *http.Request, stream bool, model string) *workBuddyOutput {
	if !stream {
		return nil
	}
	o, _ := r.Context().Value(workBuddyOutputKey{}).(*workBuddyOutput)
	if o != nil {
		o.model, o.active = model, true
	}
	return o
}

func (o *workBuddyOutput) bindStat(st *chatStat) {
	if o != nil {
		o.stat = st
	}
}

func (o *workBuddyOutput) onSuccess(callback func(time.Duration)) {
	if o != nil {
		o.successCallback = callback
	}
}

func (o *workBuddyOutput) awaitingFirst() bool {
	return o != nil && o.firstKind == ""
}

func (o *workBuddyOutput) noteChatEnd(synthesized bool) {
	o.upstreamDone = "explicit"
	if synthesized {
		o.upstreamDone = "synthesized"
	}
}

func workBuddyFinish(reason string) string {
	switch reason {
	case "":
		return ""
	case "stop", "tool_calls", "function_call":
		return "completed"
	case "length":
		return "incomplete"
	case "content_filter", "refusal", "refused":
		return "refused"
	default:
		return "failed"
	}
}

func (o *workBuddyOutput) noteChatFinish(reason string) {
	if o == nil {
		return
	}
	finish := workBuddyFinish(reason)
	o.requiresTool = o.requiresTool || reason == "tool_calls" || reason == "function_call"
	switch o.sourceFinish {
	case "", "completed":
		if finish != "" {
			o.sourceFinish = finish
		}
	case "incomplete", "refused":
		if finish == "failed" {
			o.sourceFinish = finish
		}
	}
}

func (o *workBuddyOutput) delivered(event workBuddyOutputEvent) {
	if event.terminal != "" && o.terminal != "failed" {
		o.terminal = event.terminal
	}
	if (event.kind != "" && o.firstKind == "") || event.toolAt != nil {
		now := time.Since(o.start)
		if event.kind != "" && o.firstKind == "" {
			o.firstKind, o.first = event.kind, now
		}
		if event.toolAt != nil && *event.toolAt == 0 {
			*event.toolAt = now
		}
	}
}

func (o *workBuddyOutput) confirmTool(at time.Duration) {
	if o != nil && at > 0 && !o.writeFailed && o.sourceFinish == "completed" {
		o.validTool = true
		if o.firstKind == "" || at < o.first {
			o.firstKind, o.first = "tool", at
		}
	}
}

// Classify before converting durations to whole milliseconds for logging.
func (o *workBuddyOutput) overFiveSeconds() bool {
	return o.firstKind != "" && o.first > 5*time.Second
}

func (o *workBuddyOutput) log(ctx context.Context) {
	if !o.active {
		return
	}
	var id string
	var status int
	if o.stat != nil {
		id, status = o.stat.id, o.stat.status
	}
	canceled := ctx.Err() != nil
	unconfirmedTools := o.badTools || (o.requiresTool && !o.validTool)
	log.Printf("[workbuddy_output] response_id=%q protocol=%s model=%q chat_status=%d first_ms=%d first_kind=%s over_5s=%t no_output=%t terminal=%s upstream_finish=%s upstream_done=%s unconfirmed_tools=%t write_failed=%t canceled=%t",
		id, o.protocol, sanitizeLogCell(o.model, 120), status,
		o.first.Milliseconds(), defaultString(o.firstKind, "none"), o.overFiveSeconds(), o.firstKind == "",
		defaultString(o.terminal, "absent"), defaultString(o.sourceFinish, "absent"), defaultString(o.upstreamDone, "unknown"), unconfirmedTools, o.writeFailed, canceled)
	if callback := o.successCallback; callback != nil && o.firstKind != "" && o.terminal == "completed" &&
		o.sourceFinish == "completed" && o.upstreamDone == "explicit" && status == http.StatusOK &&
		!unconfirmedTools && !o.writeFailed && !canceled {
		o.successCallback = nil
		callback(o.first)
	}
}

// Use the existing flush point. Writers with no observable flush capability
// can only confirm the write; a reported flush failure cannot confirm it.
func (o *workBuddyOutput) flush(w http.ResponseWriter) bool {
	if _, ok := w.(http.Flusher); !ok {
		return true
	}
	err := flushWorkBuddyWriter(w)
	if err == nil || errors.Is(err, http.ErrNotSupported) {
		return true
	}
	o.writeFailed = true
	return false
}

func flushWorkBuddyWriter(w http.ResponseWriter) error {
	if f, ok := w.(interface{ flushObserved() error }); ok {
		return f.flushObserved()
	}
	return http.NewResponseController(w).Flush()
}

func (o *workBuddyOutput) afterEvent(w http.ResponseWriter, event workBuddyOutputEvent, n, full int, err error) {
	if err != nil || n != full {
		o.writeFailed = true
	}
	if err == nil && o.flush(w) && n == full {
		o.delivered(event)
	}
}

func (o *workBuddyOutput) chatWriter(w http.ResponseWriter, passthrough bool) http.ResponseWriter {
	if o == nil {
		return w
	}
	switch stream := w.(type) {
	case *responsesStreamWriter:
		stream.workBuddy = o
		return w
	case *anthropicStream:
		stream.mu.Lock()
		stream.workBuddy = o
		stream.mu.Unlock()
		return w
	}
	writer := &workBuddyChatWriter{ResponseWriter: w, output: o}
	if passthrough {
		writer.raw = &workBuddyRawStream{chat: writer}
	}
	if _, ok := w.(http.Flusher); ok {
		writer.flushes = true
		return &workBuddyChatFlusher{writer}
	}
	return writer
}

type workBuddyChatWriter struct {
	http.ResponseWriter
	output        *workBuddyOutput
	flushes       bool
	raw           *workBuddyRawStream
	pending       workBuddyOutputEvent
	next          upstream.ChatEvent
	hasNext       bool
	firstRawFlush bool
	sawEnd        bool
	tools         workBuddyChatTools
}

func (w *workBuddyChatWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *workBuddyChatWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil && n == len(p) && w.raw != nil {
		w.raw.consume(p)
	}
	w.afterWrite(n, len(p), err)
	return n, err
}

func (w *workBuddyChatWriter) WriteString(s string) (int, error) {
	if w.raw != nil {
		return w.Write([]byte(s))
	}
	n, err := io.WriteString(w.ResponseWriter, s)
	w.afterWrite(n, len(s), err)
	return n, err
}

func (w *workBuddyChatWriter) afterWrite(n, full int, err error) {
	if err != nil || n != full {
		w.output.writeFailed = true
		w.next, w.hasNext, w.pending = upstream.ChatEvent{}, false, workBuddyOutputEvent{}
		return
	}
	if w.hasNext {
		w.queue(w.classify(w.next))
		w.next, w.hasNext = upstream.ChatEvent{}, false
	}
	if !w.flushes {
		w.confirm(false)
	} else if w.raw != nil && !w.firstRawFlush && (w.pending.kind != "" || w.tools.hasComplete()) {
		// The first complete effective event can be sent before the raw stream
		// ends. StreamRaw still performs its existing final flush.
		w.firstRawFlush = true
		w.flush(false)
	}
}

func (w *workBuddyChatWriter) queue(event workBuddyOutputEvent) {
	if w.pending.kind == "" {
		w.pending.kind = event.kind
	}
	if event.terminal != "" && w.pending.terminal != "failed" {
		w.pending.terminal = event.terminal
	}
}

func (w *workBuddyChatWriter) confirm(rawFinal bool) {
	w.output.delivered(w.pending)
	w.pending = workBuddyOutputEvent{}
	w.tools.confirm(w.output, w.sawEnd || rawFinal)
}

func (w *workBuddyChatWriter) ObserveChatWireEvent(event upstream.ChatEvent) {
	if event.Kind == upstream.ChatEnd {
		w.output.noteChatEnd(event.Synthesized)
	}
	w.next, w.hasNext = event, true
}

type workBuddyChatFlusher struct{ *workBuddyChatWriter }

func (w *workBuddyChatFlusher) Flush() {
	w.flush(w.raw != nil)
}

func (w *workBuddyChatWriter) flush(rawFinal bool) {
	if w.output.flush(w.ResponseWriter) {
		w.confirm(rawFinal)
	} else {
		w.pending = workBuddyOutputEvent{}
	}
}

func (w *workBuddyChatWriter) classify(event upstream.ChatEvent) workBuddyOutputEvent {
	switch event.Kind {
	case upstream.ChatFailure:
		return workBuddyOutputEvent{terminal: "failed"}
	case upstream.ChatEnd:
		w.sawEnd = true
		w.output.noteChatEnd(event.Synthesized)
		if w.output.sourceFinish == "incomplete" {
			return workBuddyOutputEvent{terminal: "incomplete"}
		}
		return workBuddyOutputEvent{terminal: "completed"}
	}
	var kind string
	choices, _ := event.Frame["choices"].([]any)
	for position, item := range choices {
		choice, _ := item.(map[string]any)
		reason, _ := choice["finish_reason"].(string)
		w.output.noteChatFinish(reason)
		delta, _ := choice["delta"].(map[string]any)
		var message map[string]any
		if w.raw != nil {
			message, _ = choice["message"].(map[string]any)
		}
		if !w.output.writeFailed {
			w.tools.observeChoice(choice["index"], position, delta, message, workBuddyFinish(reason))
		}
		if kind != "" || !w.output.awaitingFirst() || w.pending.kind != "" || w.output.terminal == "failed" || w.pending.terminal == "failed" {
			continue
		}
		kind = workBuddyChatKind(delta)
		if kind == "" && w.raw != nil {
			// Raw passthrough may include complete message snapshots.
			kind = workBuddyChatKind(message)
		}
	}
	return workBuddyOutputEvent{kind: kind}
}

func workBuddyChatKind(delta map[string]any) string {
	switch {
	case workBuddyText(delta["content"]), workBuddyText(delta["refusal"]):
		return "text"
	case workBuddyText(delta["reasoning_content"]):
		return "reasoning"
	}
	return ""
}

func workBuddyText(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) != ""
	case []any:
		for _, part := range x {
			if workBuddyText(part) {
				return true
			}
		}
	case map[string]any:
		kind, _ := x["type"].(string)
		switch kind {
		case "", "text", "output_text", "reasoning_text":
			return workBuddyOutputString(x["text"]) || workBuddyOutputString(x["content"])
		}
	}
	return false
}

func workBuddyOutputString(v any) bool {
	s, _ := v.(string)
	return strings.TrimSpace(s) != ""
}

const (
	workBuddyObservedTools = 64
	workBuddyToolArgLimit  = 256 << 10
)

type workBuddyToolSlot struct {
	choice, index int
	legacy        bool
}

type workBuddyChatTool struct {
	id, name     string
	args         strings.Builder
	at           time.Duration
	bad, pending bool
}

type workBuddyChatTools struct {
	calls    map[workBuddyToolSlot]*workBuddyChatTool
	ids      map[workBuddyToolIdentity]workBuddyToolSlot
	finished map[int]string
	pending  []*workBuddyChatTool
	argBytes int
	invalid  bool
}

type workBuddyToolIdentity struct {
	choice int
	id     string
}

func workBuddyToolIndex(raw any) (int, bool) {
	index, ok := numberInt(raw)
	if !ok || index < 0 || index >= 4096 {
		return 0, false
	}
	switch n := raw.(type) {
	case float64:
		return index, n == float64(index)
	case float32:
		return index, n == float32(index)
	case int64:
		return index, n == int64(index)
	case json.Number:
		i, err := n.Int64()
		return index, err == nil && i == int64(index)
	}
	return index, true
}

func workBuddyToolID(id string) bool {
	return id != "" && len(id) <= 256 && strings.IndexFunc(id, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) == -1
}

func workBuddyToolName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func workBuddyToolArgs(args string) bool {
	args = strings.TrimSpace(args)
	return len(args) <= workBuddyToolArgLimit && strings.HasPrefix(args, "{") && json.Valid([]byte(args))
}

func (s *workBuddyChatTools) observeChoice(rawIndex any, positional int, delta, snapshot map[string]any, finish string) {
	choice, ok := workBuddyToolIndex(rawIndex)
	if rawIndex == nil {
		choice, ok = workBuddyToolIndex(positional)
	}
	if !ok {
		s.invalid = s.invalid || delta["tool_calls"] != nil || snapshot["tool_calls"] != nil
		return
	}
	s.observeCalls(choice, delta, false)
	s.observeCalls(choice, snapshot, true)
	if finish != "" && len(s.calls) != 0 {
		if s.finished == nil {
			s.finished = make(map[int]string)
		}
		s.finished[choice] = finish
	}
}

func (s *workBuddyChatTools) observeCalls(choice int, frame map[string]any, snapshot bool) {
	if legacy, ok := frame["function_call"].(map[string]any); ok {
		s.observe(workBuddyToolSlot{choice: choice, legacy: true}, nil, legacy, snapshot)
	}
	calls, _ := frame["tool_calls"].([]any)
	for position, raw := range calls {
		call, ok := raw.(map[string]any)
		if !ok {
			s.invalid = true
			continue
		}
		index, ok := workBuddyToolIndex(call["index"])
		if snapshot && call["index"] == nil {
			index, ok = workBuddyToolIndex(position)
		}
		if !ok || call["type"] != nil && call["type"] != "function" {
			s.invalid = true
			continue
		}
		fn, _ := call["function"].(map[string]any)
		s.observe(workBuddyToolSlot{choice: choice, index: index}, call["id"], fn, snapshot)
	}
}

func (s *workBuddyChatTools) observe(slot workBuddyToolSlot, rawID any, fn map[string]any, snapshot bool) {
	call := s.calls[slot]
	if call == nil {
		if len(s.calls) >= workBuddyObservedTools {
			s.invalid = true
			return
		}
		if s.calls == nil {
			s.calls = make(map[workBuddyToolSlot]*workBuddyChatTool)
		}
		call = new(workBuddyChatTool)
		s.calls[slot] = call
	}
	id, idOK := rawID.(string)
	name, nameOK := fn["name"].(string)
	args, argsOK := fn["arguments"].(string)
	if call.bad || rawID != nil && (!idOK || id != "" && !workBuddyToolID(id)) ||
		fn["name"] != nil && !nameOK || fn["arguments"] != nil && !argsOK {
		call.bad = true
		return
	}
	if id != "" && id != call.id {
		key := workBuddyToolIdentity{choice: slot.choice, id: id}
		owner, used := s.ids[key]
		if call.id != "" || used && owner != slot {
			call.bad = true
			return
		}
		if s.ids == nil {
			s.ids = make(map[workBuddyToolIdentity]workBuddyToolSlot)
		}
		s.ids[key], call.id = slot, id
	}
	if snapshot {
		if name != "" {
			if !strings.HasPrefix(name, call.name) {
				call.bad = true
				return
			}
			name = name[len(call.name):]
		}
		if argsOK {
			if !strings.HasPrefix(args, call.args.String()) {
				call.bad = true
				return
			}
			args = args[call.args.Len():]
		}
	}
	if name != "" {
		if len(name)+len(call.name) > 64 {
			call.bad = true
			return
		}
		call.name += name
		// The first name fragment may be only a prefix. Use the time at
		// which the eventual complete name was available on the wire.
		call.at = 0
	}
	if len(args) > workBuddyToolArgLimit-s.argBytes {
		call.bad = true
		return
	}
	s.argBytes += len(args)
	call.args.WriteString(args)
	if call.at == 0 && !call.pending && (slot.legacy || call.id != "") && workBuddyToolName(call.name) {
		call.pending = true
		s.pending = append(s.pending, call)
	}
}

func (s *workBuddyChatTools) complete(slot workBuddyToolSlot, call *workBuddyChatTool) bool {
	return !call.bad && s.finished[slot.choice] == "completed" && (slot.legacy || call.id != "") &&
		workBuddyToolName(call.name) && workBuddyToolArgs(call.args.String())
}

func (s *workBuddyChatTools) hasComplete() bool {
	if len(s.finished) != 0 {
		for slot, call := range s.calls {
			if s.complete(slot, call) {
				return true
			}
		}
	}
	return false
}

func (s *workBuddyChatTools) confirm(output *workBuddyOutput, end bool) {
	for _, call := range s.pending {
		if !call.bad {
			call.at = time.Since(output.start)
		}
		call.pending = false
	}
	s.pending = s.pending[:0]
	if end {
		output.badTools = output.badTools || s.invalid
		for slot, call := range s.calls {
			if s.complete(slot, call) {
				output.confirmTool(call.at)
			} else {
				output.badTools = true
			}
		}
	}
}

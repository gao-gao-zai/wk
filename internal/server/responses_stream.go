package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"workbuddy2api/internal/upstream"
)

type responsesStreamWriter struct {
	header          http.Header
	dst             http.ResponseWriter
	workBuddy       *workBuddyOutput
	buf             bytes.Buffer
	started         bool
	passthrough     bool
	completed       bool
	terminalWritten bool
	id              string
	fallbackID      string
	model           string
	finish          string
	outputText      strings.Builder
	textStarted     bool
	textAdded       bool
	textIndex       int
	// reasoning：上游 reasoning_content 的思考流状态。started/index 与
	// 正文 text 分开管理——思考通常先于正文出现，两条 item 独立计数
	// output_index，谁先出现谁占小序号（与 Responses API 语义一致）。
	reasoningText    strings.Builder
	reasoningStarted bool
	reasoningAdded   bool
	reasoningIndex   int
	nextIndex        int
	usage            map[string]any
	calls            map[int]*responseStreamCall
	pendingOutput    []func() error
	onComplete       func(string, map[string]any) error
	// seq 是 SSE 事件的单调递增序号（sequence_number）。OpenAI Responses
	// 规范要求每个事件携带；移植自 responses-proxy 的 next_sequence_number。
	seq int64
}

type responseStreamCall struct {
	index            int
	id               string
	name             strings.Builder
	args             strings.Builder
	added            bool
	observedAt       time.Duration
	badObservedIndex bool
}

func (w *responsesStreamWriter) Header() http.Header { return w.header }
func (w *responsesStreamWriter) WriteHeader(code int) {
	if code >= 400 {
		for k, values := range w.header {
			for _, value := range values {
				w.dst.Header().Add(k, value)
			}
		}
		w.passthrough = true
		w.dst.WriteHeader(code)
	}
}
func (w *responsesStreamWriter) Write(p []byte) (int, error) {
	if w.passthrough {
		return w.dst.Write(p)
	}
	if w.completed {
		return len(p), nil
	}
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		i := bytes.Index(data, []byte("\n\n"))
		if i < 0 {
			break
		}
		frame := string(data[:i])
		w.buf.Next(i + 2)
		for _, line := range strings.Split(frame, "\n") {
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
			if err := w.WriteChatEvent(event); err != nil {
				return 0, err
			}
		}
	}
	return len(p), nil
}

// WriteChatEvent receives borrowed normalized frames synchronously. It shares
// the encoder state with legacy Write without serializing successful frames.
func (w *responsesStreamWriter) WriteChatEvent(event upstream.ChatEvent) error {
	if w.completed {
		return nil
	}
	if event.Kind == upstream.ChatEnd {
		if w.workBuddy != nil {
			w.workBuddy.noteChatEnd(event.Synthesized)
		}
		return w.complete()
	}
	chunk := event.Frame
	if rawErr, ok := chunk["error"]; ok {
		w.ensureID(chunk)
		return w.fail(rawErr)
	}
	if err := w.ensureCreated(chunk); err != nil {
		return err
	}
	if usage, ok := chunk["usage"].(map[string]any); ok {
		w.usage = upstream.MergeUsage(w.usage, usage)
	}
	if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			return w.writeChoice(choice)
		}
	}
	return nil
}

func (w *responsesStreamWriter) writeChoice(choice map[string]any) error {
	delta, _ := choice["delta"].(map[string]any)
	if text, _ := delta["content"].(string); text != "" {
		if err := w.startTextOutput(); err != nil {
			return err
		}
		w.outputText.WriteString(text)
		if w.textAdded {
			if err := w.emitTextDelta(text); err != nil {
				return err
			}
		}
	}
	if text, _ := delta["reasoning_content"].(string); text != "" {
		if err := w.startReasoningOutput(); err != nil {
			return err
		}
		w.reasoningText.WriteString(text)
		if w.reasoningAdded {
			if err := w.emitReasoningDelta(text); err != nil {
				return err
			}
		}
	}
	calls, _ := delta["tool_calls"].([]any)
	for _, raw := range calls {
		if call, ok := raw.(map[string]any); ok {
			if err := w.writeToolCall(call); err != nil {
				return err
			}
		}
	}
	if finish, _ := choice["finish_reason"].(string); finish != "" {
		w.workBuddy.noteChatFinish(finish)
		w.finish = finish
		return w.flushPendingOutput()
	}
	return nil
}

func (w *responsesStreamWriter) writeToolCall(call map[string]any) error {
	index, _ := numberInt(call["index"])
	state := w.calls[index]
	if state == nil {
		if w.calls == nil {
			w.calls = make(map[int]*responseStreamCall)
		}
		state = &responseStreamCall{index: w.nextIndex}
		w.nextIndex++
		w.calls[index] = state
		// Parameters can start before the name is complete. Responses only
		// declares the name once, so wait for the choice to finish. Queue
		// one start per item and keep its buffered data in the item itself.
		w.pendingOutput = append(w.pendingOutput, func() error { return w.startToolOutput(index, state) })
	}
	if w.workBuddy != nil {
		_, valid := workBuddyToolIndex(call["index"])
		state.badObservedIndex = state.badObservedIndex || !valid
	}
	fn, _ := call["function"].(map[string]any)
	id, _ := call["id"].(string)
	name, _ := fn["name"].(string)
	args, _ := fn["arguments"].(string)
	if state.added && (name != "" || (id != "" && id != state.id)) {
		return w.failToolOutput("upstream changed a tool call after finish_reason")
	}
	if id != "" {
		state.id = id
	}
	state.name.WriteString(name)
	state.args.WriteString(args)
	if state.added && args != "" {
		return w.emitToolArgumentsDelta(state, args)
	}
	return nil
}

func (w *responsesStreamWriter) startToolOutput(index int, state *responseStreamCall) error {
	if state.name.Len() == 0 {
		return w.failToolOutput("upstream tool call is missing a name")
	}
	if state.id == "" {
		state.id = fmt.Sprintf("call-%s-%d", w.id, index)
	}
	state.added = true
	var event workBuddyOutputEvent
	if w.workBuddy != nil && !state.badObservedIndex && workBuddyToolID(state.id) && workBuddyToolName(state.name.String()) {
		event.toolAt = &state.observedAt
	}
	if err := w.emitObserved("response.output_item.added", map[string]any{"type": "response.output_item.added", "response_id": w.id, "output_index": state.index, "item": map[string]any{"id": state.id, "type": "function_call", "status": "in_progress", "call_id": state.id, "name": state.name.String(), "arguments": ""}}, event); err != nil {
		return err
	}
	if state.args.Len() > 0 {
		return w.emitToolArgumentsDelta(state, state.args.String())
	}
	return nil
}

func (w *responsesStreamWriter) emitToolArgumentsDelta(state *responseStreamCall, args string) error {
	return w.emit("response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "response_id": w.id, "output_index": state.index, "item_id": state.id, "call_id": state.id, "delta": args})
}

func (w *responsesStreamWriter) fail(rawErr any) error {
	w.completed = true
	w.pendingOutput = nil
	if err := w.emitObserved("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": w.id, "object": "response", "status": "failed", "error": rawErr}}, workBuddyOutputEvent{terminal: "failed"}); err != nil {
		return err
	}
	return w.emitDone()
}

func (w *responsesStreamWriter) failToolOutput(message string) error {
	if err := w.fail(map[string]any{"type": "upstream_error", "message": message}); err != nil {
		return err
	}
	return errors.New(message)
}

func (w *responsesStreamWriter) startOutput(start func() error) error {
	if len(w.pendingOutput) == 0 {
		return start()
	}
	w.pendingOutput = append(w.pendingOutput, start)
	return nil
}

func (w *responsesStreamWriter) flushPendingOutput() error {
	pending := w.pendingOutput
	w.pendingOutput = nil
	for _, start := range pending {
		if err := start(); err != nil {
			return err
		}
	}
	return nil
}

func (w *responsesStreamWriter) ensureID(chunk map[string]any) {
	if w.id == "" {
		w.id = upstream.ResponseID(chunk)
	}
	if w.id == "" {
		w.id = upstream.ResponseIDFromHeader(w.header)
	}
	if w.id == "" {
		w.id = w.fallbackID
	}
	if w.id == "" {
		w.id = newResponseID()
	}
	if w.dst.Header().Get("X-Request-Id") == "" {
		w.dst.Header().Set("X-Request-Id", w.id)
	}
	if w.model == "" && chunk != nil {
		w.model, _ = chunk["model"].(string)
	}
}

func (w *responsesStreamWriter) ensureCreated(chunk map[string]any) error {
	w.ensureID(chunk)
	if w.started {
		return nil
	}
	return w.emit("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": w.id, "object": "response", "status": "in_progress", "model": w.model}})
}

func (w *responsesStreamWriter) complete() error {
	if w.completed {
		return nil
	}
	w.completed = true
	w.ensureID(nil)
	if err := w.flushPendingOutput(); err != nil {
		return err
	}
	text := w.outputText.String()
	reasoning := w.reasoningText.String()
	output := make([]any, w.nextIndex)
	if w.reasoningStarted {
		output[w.reasoningIndex] = reasoningOutputItem(w.reasoningItemID(), reasoning)
	}
	if w.textStarted {
		output[w.textIndex] = map[string]any{"id": w.id + "-item", "type": "message", "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
	}
	indexes := make([]int, 0, len(w.calls))
	for index := range w.calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		call := w.calls[index]
		item := map[string]any{"id": call.id, "type": "function_call", "status": "completed", "call_id": call.id, "name": call.name.String(), "arguments": call.args.String()}
		output[call.index] = item
	}
	status := "completed"
	response := map[string]any{"id": w.id, "object": "response", "status": status, "model": w.model, "output": output, "output_text": text}
	if w.finish == "length" {
		status = "incomplete"
		response["status"] = status
		response["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	if w.usage != nil {
		response["usage"] = responseUsage(w.usage)
	}
	if w.onComplete != nil {
		assistant := map[string]any{"role": "assistant", "content": text}
		if reasoning != "" {
			assistant["reasoning_content"] = reasoning
		}
		if len(indexes) > 0 {
			toolCalls := make([]any, 0, len(indexes))
			for _, index := range indexes {
				call := w.calls[index]
				toolCalls = append(toolCalls, map[string]any{"id": call.id, "type": "function", "function": map[string]any{"name": call.name.String(), "arguments": call.args.String()}})
			}
			assistant["tool_calls"] = toolCalls
		}
		responseHistoryResult(response, w.onComplete(w.id, assistant))
	}
	// Finish each item in its allocated output slot. Clients that append items
	// on output_item.done must see the same order as response.completed.output.
	for index, raw := range output {
		item := raw.(map[string]any)
		itemID := item["id"]
		switch item["type"] {
		case "function_call":
			if err := w.emit("response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "response_id": w.id, "item_id": itemID, "output_index": index, "arguments": item["arguments"]}); err != nil {
				return err
			}
		case "reasoning":
			if err := w.emit("response.reasoning_text.done", map[string]any{"type": "response.reasoning_text.done", "response_id": w.id, "item_id": itemID, "output_index": index, "content_index": 0, "text": reasoning}); err != nil {
				return err
			}
		case "message":
			if err := w.emit("response.output_text.done", map[string]any{"type": "response.output_text.done", "response_id": w.id, "item_id": itemID, "output_index": index, "content_index": 0, "text": text}); err != nil {
				return err
			}
			if err := w.emit("response.content_part.done", map[string]any{"type": "response.content_part.done", "response_id": w.id, "item_id": itemID, "output_index": index, "content_index": 0, "part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}); err != nil {
				return err
			}
		}
		if err := w.emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "response_id": w.id, "output_index": index, "item": item}); err != nil {
			return err
		}
	}
	event := "response.completed"
	if status == "incomplete" {
		event = "response.incomplete"
	}
	if err := w.emitObserved(event, map[string]any{"type": event, "response": response}, workBuddyOutputEvent{terminal: status}); err != nil {
		return err
	}
	// A number of OpenAI-compatible clients, including DSH, require the
	// terminal Chat Completions sentinel even when the payload uses Responses
	// lifecycle events. Keep both protocols well formed.
	if err := w.emitDone(); err != nil {
		return err
	}
	w.confirmObservedTools()
	w.terminalWritten = true
	return nil
}

func (w *responsesStreamWriter) confirmObservedTools() {
	if w.workBuddy == nil || len(w.calls) == 0 {
		return
	}
	if len(w.calls) > workBuddyObservedTools {
		w.workBuddy.badTools = true
		return
	}
	bytesLeft := workBuddyToolArgLimit
	seen := make(map[string]bool, len(w.calls))
	for _, call := range w.calls {
		if call.observedAt == 0 || seen[call.id] || call.args.Len() > bytesLeft || !workBuddyToolArgs(call.args.String()) {
			w.workBuddy.badTools = true
			return
		}
		seen[call.id] = true
		bytesLeft -= call.args.Len()
	}
	for _, call := range w.calls {
		w.workBuddy.confirmTool(call.observedAt)
	}
}

func (w *responsesStreamWriter) startTextOutput() error {
	if w.textStarted {
		return nil
	}
	w.textStarted = true
	w.textIndex = w.nextIndex
	w.nextIndex++
	return w.startOutput(w.emitTextStart)
}

func (w *responsesStreamWriter) emitTextStart() error {
	w.textAdded = true
	itemID := w.id + "-item"
	if err := w.emit("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "response_id": w.id, "output_index": w.textIndex,
		"item": map[string]any{"id": itemID, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}},
	}); err != nil {
		return err
	}
	if err := w.emit("response.content_part.added", map[string]any{
		"type": "response.content_part.added", "response_id": w.id, "item_id": itemID,
		"output_index": w.textIndex, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	}); err != nil {
		return err
	}
	if w.outputText.Len() > 0 {
		return w.emitTextDelta(w.outputText.String())
	}
	return nil
}

func (w *responsesStreamWriter) emitTextDelta(text string) error {
	var event workBuddyOutputEvent
	if w.workBuddy.awaitingFirst() && strings.TrimSpace(text) != "" {
		event.kind = "text"
	}
	return w.emitObserved("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "response_id": w.id, "item_id": w.id + "-item", "output_index": w.textIndex, "content_index": 0, "delta": text}, event)
}

// reasoningItemID 思考 item 的 id。按 Responses API 的惯例（rs_ 前缀）与
// 正文 item（<resp>-item）区分开，客户端可独立追踪两类 item。
func (w *responsesStreamWriter) reasoningItemID() string {
	return w.id + "-reasoning"
}

// startReasoningOutput 为首个 reasoning_content 片段分配 output_index。
func (w *responsesStreamWriter) startReasoningOutput() error {
	if w.reasoningStarted {
		return nil
	}
	w.reasoningStarted = true
	w.reasoningIndex = w.nextIndex
	w.nextIndex++
	return w.startOutput(w.emitReasoningStart)
}

func (w *responsesStreamWriter) emitReasoningStart() error {
	w.reasoningAdded = true
	if err := w.emit("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "response_id": w.id, "output_index": w.reasoningIndex,
		"item": map[string]any{"id": w.reasoningItemID(), "type": "reasoning", "status": "in_progress", "summary": []any{}, "content": []any{}},
	}); err != nil {
		return err
	}
	if w.reasoningText.Len() > 0 {
		return w.emitReasoningDelta(w.reasoningText.String())
	}
	return nil
}

func (w *responsesStreamWriter) emitReasoningDelta(text string) error {
	var event workBuddyOutputEvent
	if w.workBuddy.awaitingFirst() && strings.TrimSpace(text) != "" {
		event.kind = "reasoning"
	}
	return w.emitObserved("response.reasoning_text.delta", map[string]any{"type": "response.reasoning_text.delta", "response_id": w.id, "item_id": w.reasoningItemID(), "output_index": w.reasoningIndex, "content_index": 0, "delta": text}, event)
}

func (w *responsesStreamWriter) emit(event string, v map[string]any) error {
	return w.emitObserved(event, v, workBuddyOutputEvent{})
}

func (w *responsesStreamWriter) emitObserved(event string, v map[string]any, observed workBuddyOutputEvent) error {
	raw, _ := json.Marshal(v)
	if !w.started {
		upstream.CopyResponseIDHeaders(w.dst.Header(), w.header)
		w.dst.Header().Set("Content-Type", "text/event-stream")
		w.dst.Header().Set("Cache-Control", "no-cache")
		w.dst.Header().Set("X-Accel-Buffering", "no")
		w.dst.WriteHeader(http.StatusOK)
		w.started = true
	}
	n, err := fmt.Fprintf(w.dst, "event: %s\ndata: %s\n\n", event, raw)
	if w.workBuddy != nil {
		w.workBuddy.afterEvent(w.dst, observed, n, len("event: \ndata: \n\n")+len(event)+len(raw), err)
	} else if f, ok := w.dst.(http.Flusher); ok && err == nil {
		f.Flush()
	}
	return err
}

func (w *responsesStreamWriter) emitDone() error {
	const done = "data: [DONE]\n\n"
	n, err := io.WriteString(w.dst, done)
	if w.workBuddy != nil {
		w.workBuddy.afterEvent(w.dst, workBuddyOutputEvent{}, n, len(done), err)
	} else if f, ok := w.dst.(http.Flusher); ok && err == nil {
		f.Flush()
	}
	return err
}

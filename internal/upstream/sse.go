// sse.go 处理上游 SSE 流：聚合成单个 OpenAI 响应，或透传给客户端。
package upstream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// maxSSELineBytes 单帧上限。真实帧远小于此（通常 < 64 KiB），
// 上限只用来兜住"上游不断开、也永远不发换行"的情况。
const maxSSELineBytes = 1 << 20

// maxAccumulatedBytes 聚合后正文上限。单帧有界并不够：大量"各自合法"的小帧
// 累加起来同样可以吃掉内存，所以累加器也要有天花板。
const maxAccumulatedBytes = 8 << 20

var errSSELineTooLong = errors.New("sse: frame exceeds maximum size")

// errAccumulatedTooLarge 聚合正文超过上限。
var errAccumulatedTooLarge = errors.New("sse: aggregated content exceeds maximum size")

// readBoundedLine 读一行，但超过 max 字节就报错。
//
// ReadString 会把整行读进内存：上游只要一直不发 '\n'，返回的字符串就能无限增长
// （bufio 的缓冲区是固定的，但返回的 string 不是）。这里改用 ReadSlice，靠
// bufio.ErrBufferFull 作为"缓冲填满仍未换行"的信号，逐段累加并在超限时放弃。
func readBoundedLine(br *bufio.Reader, max int) (string, error) {
	var sb strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		sb.Write(chunk)
		if sb.Len() > max {
			return "", errSSELineTooLong
		}
		switch err {
		case nil:
			return sb.String(), nil
		case bufio.ErrBufferFull:
			continue
		default:
			return sb.String(), err
		}
	}
}

// Aggregate 读取完整 SSE 流，聚合 delta.content 为单个 OpenAI chat.completion 响应。
// 分片/半行由 bufio.Reader.ReadString 处理；遇到 "data: [DONE]" 结束。
// tool_calls 按 index 合并，函数名和参数均可分片到达。
func Aggregate(r io.Reader) (map[string]any, error) {
	return AggregateWithID(r, "")
}

// AggregateWithID aggregates an upstream stream and uses fallbackID only when
// WorkBuddy did not include an identifier in any SSE frame.
func AggregateWithID(r io.Reader, fallbackID string) (map[string]any, error) {
	return ChatOutput{fallbackID: fallbackID}.Aggregate(r)
}

// ChatOutput carries request-scoped hints for ambiguous tool-name deltas.
// Both encoders interpret the same wire events. Raw passthrough bypasses them.
type ChatOutput struct {
	fallbackID string
	tools      []any
}

func NewChatOutput(doc map[string]any, fallbackID string) ChatOutput {
	tools, _ := doc["tools"].([]any)
	return ChatOutput{fallbackID: fallbackID, tools: tools}
}

func (o ChatOutput) Aggregate(r io.Reader) (map[string]any, error) {
	fallbackID := o.fallbackID
	decoder := newChatDecoder(r)
	state := newChatSemantic(o.tools)
	gotDone := false
	for {
		line := decoder.next()
		if line.err != nil && line.err != io.EOF {
			return nil, line.err
		}
		if line.valid {
			switch line.event.Kind {
			case ChatEnd:
				gotDone = true
			case ChatFailure:
				return nil, fmt.Errorf("upstream returned an error: %v", line.event.Frame["error"])
			case ChatFrame:
				frame, err := state.normalize(line.event.Frame, fallbackID)
				if err != nil {
					return nil, err
				}
				if err := state.observe(frame); err != nil {
					return nil, err
				}
			}
		}
		if gotDone || line.err == io.EOF {
			break
		}
	}
	return state.aggregate(fallbackID, gotDone)
}

// contentText accepts both the traditional string content and newer content
// part arrays used by some OpenAI-compatible upstreams.
func contentText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		var out strings.Builder
		for _, part := range v {
			out.WriteString(contentText(part))
		}
		return out.String()
	case map[string]any:
		if text, _ := v["text"].(string); text != "" {
			return text
		}
		if text, _ := v["content"].(string); text != "" {
			return text
		}
	}
	return ""
}

// mergeToolCallDelta 合并工具元数据和参数。name 来自规范化阶段的累计名称。
func mergeToolCallDelta(merged, delta map[string]any, name string, arguments *strings.Builder) {
	if v, ok := delta["id"].(string); ok && v != "" {
		merged["id"] = v
	}
	if v, ok := delta["type"].(string); ok && v != "" {
		merged["type"] = v
	}
	df, _ := delta["function"].(map[string]any)
	if df == nil {
		return
	}
	mf, _ := merged["function"].(map[string]any)
	if mf == nil {
		mf = map[string]any{}
		merged["function"] = mf
	}
	if name != "" {
		mf["name"] = name
	}
	if v, ok := df["arguments"].(string); ok && v != "" {
		arguments.WriteString(v)
		mf["arguments"] = arguments.String()
	}
}

// sseError recognizes the provider's business envelope as well as OpenAI errors.
// It does not classify account health or introduce a retry policy. Content and
// tool arguments are never searched: BusinessCode only walks envelope fields.
func sseError(obj map[string]any, raw []byte) (any, bool) {
	if value := obj["error"]; value != nil {
		return value, true
	}
	if code := BusinessCode(raw); code != 0 {
		message, _ := obj["msg"].(string)
		if message == "" {
			message, _ = obj["message"].(string)
		}
		if message == "" {
			message = fmt.Sprintf("upstream returned business error %d", code)
		}
		return map[string]any{"type": "upstream_error", "code": code, "message": message}, true
	}
	return nil, false
}

// sortInts 升序排序（避免引 sort 包只为三行）。
func sortInts(a []int) {
	for i := 0; i < len(a)-1; i++ {
		for j := i + 1; j < len(a); j++ {
			if a[j] < a[i] {
				a[i], a[j] = a[j], a[i]
			}
		}
	}
}

// normalizeFrame 以 OpenAI 流式规范白名单重建帧：仅保留标准字段，
// 剔除上游噪声（finish_reason:"" → null、空 content/refusal、空 tool_calls 列表、
// 空占位 function_call、顶层未知字段），空 delta 键一律省略，
// usage 缺失 → null，保证任意标准客户端按规范解析。
func normalizeFrame(obj map[string]any) map[string]any {
	return normalizeFrameWithID(obj, "")
}

func normalizeFrameWithID(obj map[string]any, fallbackID string) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"id", "object", "created", "model", "system_fingerprint", "service_tier"} {
		if v, ok := obj[k]; ok && v != nil {
			out[k] = v
		}
	}
	copyResponseIDFields(out, obj)
	if _, ok := out["object"]; !ok {
		out["object"] = "chat.completion.chunk"
	}
	if id := ResponseID(obj); id != "" {
		out["id"] = id
	} else if fallbackID != "" {
		out["id"] = fallbackID
	} else {
		out["id"] = "chatcmpl-wb2api"
	}
	if chs, ok := obj["choices"].([]any); ok {
		nchs := make([]any, 0, len(chs))
		for _, ci := range chs {
			c, ok := ci.(map[string]any)
			if !ok {
				continue
			}
			nc := map[string]any{}
			if idx, ok := c["index"]; ok {
				nc["index"] = idx
			}
			delta := map[string]any{}
			if d, ok := c["delta"].(map[string]any); ok {
				if v, ok := d["role"].(string); ok && v != "" {
					delta["role"] = v
				}
				if v := contentText(d["content"]); v != "" {
					delta["content"] = v
				}
				if v := contentText(d["reasoning_content"]); v != "" {
					delta["reasoning_content"] = v
				}
				if v := contentText(d["refusal"]); v != "" {
					delta["refusal"] = v
				}
				if tcs, ok := d["tool_calls"].([]any); ok && len(tcs) > 0 {
					delta["tool_calls"] = tcs
				}
				if fc, ok := d["function_call"]; ok && fc != nil {
					// 空占位 function_call（name/arguments 全空）视为噪声剔除
					keep := false
					if fcm, ok2 := fc.(map[string]any); ok2 {
						n, _ := fcm["name"].(string)
						a, _ := fcm["arguments"].(string)
						keep = n != "" || a != ""
					} else {
						keep = true
					}
					if keep {
						delta["function_call"] = fc
					}
				}
			}
			// A few compatible upstreams send the completed assistant message
			// in a stream frame instead of delta. Convert it to delta so the
			// downstream Responses adapter does not lose the only text.
			if msg, ok := c["message"].(map[string]any); ok {
				if text := contentText(msg["content"]); text != "" {
					delta["content"] = text
				}
				if text := contentText(msg["reasoning_content"]); text != "" {
					delta["reasoning_content"] = text
				}
				if text := contentText(msg["refusal"]); text != "" {
					delta["refusal"] = text
				}
			}
			if msg, ok := c["message"].(map[string]any); ok {
				if calls := normalizedToolCalls(msg); len(calls) > 0 {
					delta["tool_calls"] = calls
				}
			}
			if _, exists := delta["tool_calls"]; !exists {
				if calls := normalizedToolCalls(delta); len(calls) > 0 {
					delta["tool_calls"] = calls
				}
			}
			delete(delta, "function_call")
			nc["delta"] = delta
			if fr, ok := c["finish_reason"].(string); ok && fr != "" {
				nc["finish_reason"] = fr
			} else {
				nc["finish_reason"] = nil
			}
			nchs = append(nchs, nc)
		}
		out["choices"] = nchs
	}
	if u, ok := obj["usage"]; ok {
		out["usage"] = u
	} else {
		out["usage"] = nil
	}
	return out
}

// Stream keeps the existing normalized SSE behavior.
func Stream(w http.ResponseWriter, r io.Reader) error {
	return StreamWithOptions(w, r, false)
}

// StreamWithOptions forwards upstream SSE with optional raw passthrough.
// Raw passthrough deliberately skips normalization and [DONE] repair so the
// client receives the upstream bytes as-is.
func StreamWithOptions(w http.ResponseWriter, r io.Reader, passthrough bool) error {
	return StreamWithOptionsAndID(w, r, passthrough, "")
}

// StreamWithOptionsAndID behaves like StreamWithOptions and uses fallbackID
// only for normalized frames that do not carry their own WorkBuddy ID.
func StreamWithOptionsAndID(w http.ResponseWriter, r io.Reader, passthrough bool, fallbackID string) error {
	return ChatOutput{fallbackID: fallbackID}.Stream(w, r, passthrough)
}

// StreamRaw copies upstream SSE bytes without changing frames or sentinels.
func StreamRaw(w http.ResponseWriter, r io.Reader) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-WorkBuddy-Passthrough", "true")
	fl, _ := w.(http.Flusher)
	if n, err := io.Copy(w, r); err != nil {
		return err
	} else if n > 0 && fl != nil {
		fl.Flush()
	}
	return nil
}

// streamNormalized forwards upstream SSE frame-by-frame after normalizing it
// to the OpenAI-compatible shape.
func streamNormalized(w http.ResponseWriter, r io.Reader) error {
	return ChatOutput{}.Stream(w, r, false)
}

func (o ChatOutput) Stream(w http.ResponseWriter, r io.Reader, passthrough bool) error {
	if passthrough {
		return StreamRaw(w, r)
	}
	fallbackID := o.fallbackID
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	sink, structured := w.(ChatEventSink)
	wire, _ := w.(ChatWireObserver)
	deliver := func(event ChatEvent) error {
		if structured {
			return sink.WriteChatEvent(event)
		}
		payload := "[DONE]"
		if event.Kind != ChatEnd {
			raw, err := json.Marshal(event.Frame)
			if err != nil {
				return err
			}
			payload = string(raw)
		}
		if wire != nil {
			wire.ObserveChatWireEvent(event)
		}
		return writeRawPayload(w, payload, fl)
	}
	failure := func(code, message string) error {
		e := map[string]any{"type": "upstream_error", "message": message}
		if code != "" {
			e["code"] = code
		}
		return deliver(ChatEvent{Kind: ChatFailure, Frame: map[string]any{"error": e}})
	}
	state := newChatSemantic(o.tools)
	// Successful stream frames carry usage directly to their encoder. Only the
	// aggregate consumer retains a merged copy in the common semantic state.
	state.collectUsage = false
	fallbackEmitted := false
	emitFallback := func() error {
		text := state.fallbackText()
		if fallbackEmitted || text == "" {
			return nil
		}
		fallbackEmitted = true
		frame := map[string]any{
			"id": state.streamID, "object": "chat.completion.chunk", "model": state.streamModel,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}, "finish_reason": nil}},
			"usage":   nil,
		}
		return deliver(ChatEvent{Kind: ChatFrame, Frame: frame})
	}
	decoder := newChatDecoder(r)
	var readErr, protocolErr, semanticErr error
	var overflow, gotDone bool
readLoop:
	for {
		line := decoder.next()
		if errors.Is(line.err, errSSELineTooLong) {
			// Legacy Chat returned immediately on an overlong line. Structured
			// consumers still need an explicit failure and transport close.
			if structured {
				if err := failure("response_too_large", line.err.Error()); err != nil {
					return err
				}
				if err := deliver(ChatEvent{Kind: ChatEnd, Synthesized: true}); err != nil {
					return err
				}
			}
			return line.err
		}
		if line.valid {
			switch line.event.Kind {
			case ChatEnd:
				gotDone = true
				break readLoop
			case ChatFailure:
				protocolErr = fmt.Errorf("upstream returned an error: %v", line.event.Frame["error"])
				if err := deliver(line.event); err != nil {
					return err
				}
				break readLoop
			case ChatFrame:
				frame, err := state.normalize(line.event.Frame, fallbackID)
				if err != nil {
					semanticErr = err
					break readLoop
				}
				overflow = state.observe(frame) != nil
				if h.Get("X-Request-Id") == "" {
					h.Set("X-Request-Id", state.streamID)
				}
				if state.frameFinished {
					if err := emitFallback(); err != nil {
						return err
					}
				}
				if err := deliver(ChatEvent{Kind: ChatFrame, Frame: frame}); err != nil {
					return err
				}
				if overflow {
					break readLoop
				}
			}
		} else if !structured {
			// Legacy Chat retains invalid JSON and non-data lines. Converters
			// have always ignored these lines.
			if line.data {
				if err := writeRawPayload(w, line.payload, fl); err != nil {
					return err
				}
			} else if line.other != "" {
				if _, err := io.WriteString(w, line.other); err != nil {
					return err
				}
				if fl != nil {
					fl.Flush()
				}
			}
		}
		if line.err != nil {
			if line.err != io.EOF {
				readErr = line.err
			}
			break
		}
	}
	var result error
	switch {
	case readErr != nil:
		code, message := "upstream_stream_error", "upstream stream interrupted before completion"
		var timeout net.Error
		if errors.Is(readErr, context.DeadlineExceeded) || (errors.As(readErr, &timeout) && timeout.Timeout()) {
			code, message = "upstream_timeout", "upstream stream timed out before completion"
		}
		if err := failure(code, message); err != nil {
			return err
		}
		result = fmt.Errorf("upstream stream read failed: %w", readErr)
	case protocolErr != nil:
		result = protocolErr
	case semanticErr != nil:
		code := "upstream_parse"
		if errors.Is(semanticErr, errAccumulatedTooLarge) {
			code = "response_too_large"
		}
		if err := failure(code, semanticErr.Error()); err != nil {
			return err
		}
		result = semanticErr
	case state.validEvents == 0:
		if err := failure("", "empty upstream stream"); err != nil {
			return err
		}
		result = fmt.Errorf("upstream stream contained no valid data events")
	case overflow:
		if err := failure("response_too_large", errAccumulatedTooLarge.Error()); err != nil {
			return err
		}
		result = fmt.Errorf("upstream response exceeded the maximum size")
	default:
		if err := emitFallback(); err != nil {
			return err
		}
		if len(state.toolCalls) > 0 && (!state.finished || !state.toolsValid()) {
			if err := failure("", "truncated tool call"); err != nil {
				return err
			}
			result = fmt.Errorf("upstream completed response contained no content")
		} else if state.content.Len() == 0 && !fallbackEmitted && len(state.toolCalls) == 0 {
			if err := failure("", "upstream completed response contained no content"); err != nil {
				return err
			}
			result = fmt.Errorf("upstream completed response contained no content")
		}
	}
	// End closes transport and cannot override a preceding business failure.
	if err := deliver(ChatEvent{Kind: ChatEnd, Synthesized: !gotDone}); err != nil {
		return err
	}
	return result
}

func writeRawPayload(w io.Writer, payload string, fl http.Flusher) error {
	if _, err := io.WriteString(w, "data: "+payload+"\n\n"); err != nil {
		return err
	}
	if fl != nil {
		fl.Flush()
	}
	return nil
}

// normalizedToolCalls accepts modern calls and the legacy single-function shape.
func normalizedToolCalls(message map[string]any) []any {
	if calls, ok := message["tool_calls"].([]any); ok && len(calls) > 0 {
		out := make([]any, 0, len(calls))
		for i, raw := range calls {
			call, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			copy := make(map[string]any, len(call)+1)
			for k, v := range call {
				copy[k] = v
			}
			if _, ok := copy["index"]; !ok {
				copy["index"] = float64(i)
			}
			out = append(out, copy)
		}
		return out
	}
	if fn, ok := message["function_call"].(map[string]any); ok {
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		if name != "" || args != "" {
			return []any{map[string]any{"index": float64(0), "type": "function", "function": fn}}
		}
	}
	return nil
}

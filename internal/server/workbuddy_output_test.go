package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/upstream"
)

type workBuddyFlushTestWriter struct {
	*httptest.ResponseRecorder
	lastWrite  string
	failFlush  string
	failWrite  string
	flushCount int
}

func (w *workBuddyFlushTestWriter) Write(p []byte) (int, error) {
	w.lastWrite = string(p)
	if w.failWrite != "" && strings.Contains(w.lastWrite, w.failWrite) {
		return 0, errors.New("test write failed")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *workBuddyFlushTestWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *workBuddyFlushTestWriter) FlushError() error {
	w.flushCount++
	if w.failFlush != "" && strings.Contains(w.lastWrite, w.failFlush) {
		return errors.New("test flush failed")
	}
	w.Flush()
	return nil
}

func newWorkBuddyOutputTest(t *testing.T, path string) *workBuddyOutput {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, nil)
	protocol := workBuddyOutputProtocol(r)
	if protocol == "" {
		t.Fatal("missing output protocol")
	}
	r, output := withWorkBuddyOutput(r, protocol)
	if observeWorkBuddyOutput(convertedChatRequest(r), false, "glm-5.2") != nil {
		t.Fatal("synchronous request activated stream observation")
	}
	if got := observeWorkBuddyOutput(convertedChatRequest(r), true, "glm-5.2"); got != output {
		t.Fatal("converted request did not retain ingress observation")
	}
	output.bindStat(&chatStat{id: "test-response", status: 200})
	return output
}

func TestWorkBuddyOutputFiveSecondBoundary(t *testing.T) {
	for _, extra := range []time.Duration{0, time.Nanosecond} {
		synctest.Test(t, func(t *testing.T) {
			o := newWorkBuddyOutputTest(t, "/v1/chat/completions")
			w := o.chatWriter(httptest.NewRecorder(), true)
			time.Sleep(2 * time.Second)
			if _, err := io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n: ping\n\n"); err != nil {
				t.Fatal(err)
			}
			if !o.awaitingFirst() {
				t.Fatal("empty role or ping counted as first content")
			}
			time.Sleep(3*time.Second + extra)
			if _, err := io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"); err != nil {
				t.Fatal(err)
			}
			if o.first.Milliseconds() != 5000 || o.firstKind != "text" || o.overFiveSeconds() != (extra > 0) {
				t.Fatalf("first=%v kind=%s over=%v", o.first, o.firstKind, o.overFiveSeconds())
			}
		})
	}
}

func TestWorkBuddyOutputChat(t *testing.T) {
	const wire = ": ping\n\n" +
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\" \"}}]}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":2},\"choices\":[]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"redacted_reasoning\":\"hidden\",\"reasoning_content\":\"visible reasoning\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"actual text\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	baseline := httptest.NewRecorder()
	if err := upstream.Stream(baseline, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, failFlush, failWrite, firstKind, terminal string
	}{
		{name: "first visible reasoning", firstKind: "reasoning", terminal: "completed"},
		{name: "failed reasoning flush", failFlush: "visible reasoning", firstKind: "text", terminal: "completed"},
		{name: "failed reasoning write", failWrite: "visible reasoning"},
		{name: "failed terminal flush", failFlush: "[DONE]", firstKind: "reasoning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newWorkBuddyOutputTest(t, "/v1/chat/completions")
			dst := &workBuddyFlushTestWriter{ResponseRecorder: httptest.NewRecorder(), failFlush: tc.failFlush, failWrite: tc.failWrite}
			samples := 0
			o.onSuccess(func(d time.Duration) {
				samples++
				if d <= 0 {
					t.Errorf("first effective output duration = %v", d)
				}
			})
			err := upstream.Stream(o.chatWriter(dst, false), strings.NewReader(wire))
			if (err != nil) != (tc.failWrite != "") {
				t.Fatalf("unexpected stream error: %v", err)
			}
			if o.firstKind != tc.firstKind || o.terminal != tc.terminal || o.writeFailed != (tc.failWrite != "" || tc.failFlush != "") {
				t.Fatalf("first=%q terminal=%q write_failed=%v", o.firstKind, o.terminal, o.writeFailed)
			}
			if samples != 0 {
				t.Fatal("sample was recorded before the HTTP handler ended")
			}
			o.log(context.Background())
			if tc.failFlush == "" && tc.failWrite == "" {
				if samples != 1 || dst.Body.String() != baseline.Body.String() || o.upstreamDone != "explicit" {
					t.Fatalf("samples=%d upstream terminal=%q or Chat output changed", samples, o.upstreamDone)
				}
			} else if samples != 0 {
				t.Fatal("failed stream was accepted as a successful sample")
			}
		})
	}
}

type workBuddyRawTestReader struct {
	chunks []string
	onRead func(int)
	next   int
}

func (r *workBuddyRawTestReader) Read(p []byte) (int, error) {
	r.onRead(r.next)
	if r.next == len(r.chunks) {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[r.next])
	r.next++
	return n, nil
}

func TestWorkBuddyOutputRawFirstFlushBeforeEOF(t *testing.T) {
	for _, fail := range []bool{false, true} {
		o := newWorkBuddyOutputTest(t, "/chat/completions")
		dst := &workBuddyFlushTestWriter{ResponseRecorder: httptest.NewRecorder()}
		if fail {
			// This writer sees one transport chunk at a time. The beginning
			// of the same JSON string was written in the preceding chunk.
			dst.failFlush = `end"`
		}
		chunks := []string{
			": heartbeat\r", "\n\r\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"fragment ",
			"end\"}}]}\r\n\r",
			"\ndata: {\"choices\":[{\"delta\":{\"content\":\"later\"},\"finish_reason\":\"stop\"}]}\n\n",
			"data: [DONE]\n\n",
		}
		reader := &workBuddyRawTestReader{chunks: chunks, onRead: func(next int) {
			switch next {
			case 3:
				if dst.flushCount != 0 {
					t.Fatal("flushed a partial event")
				}
			case 4, len(chunks):
				if dst.flushCount != 1 || (o.firstKind == "text") == fail {
					t.Fatalf("before EOF: first=%q flushes=%d first_flush_failed=%v", o.firstKind, dst.flushCount, fail)
				}
			}
		}}
		if err := upstream.StreamRaw(o.chatWriter(dst, true), reader); err != nil {
			t.Fatal(err)
		}
		if o.firstKind != "text" || o.terminal != "completed" || o.sourceFinish != "completed" || o.upstreamDone != "explicit" ||
			dst.flushCount != 2 || o.writeFailed != fail {
			t.Fatalf("first=%q terminal=%q upstream=%q flushes=%d write_failed=%v", o.firstKind, o.terminal, o.upstreamDone, dst.flushCount, o.writeFailed)
		}
		if dst.Body.String() != strings.Join(chunks, "") {
			t.Fatal("raw passthrough bytes changed")
		}
	}
}

func TestWorkBuddyOutputNoSuccessfulSampleForUnconfirmedCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, end string
		canceled  bool
	}{
		{name: "synthesized"},
		{name: "canceled", end: "data: [DONE]\n\n", canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newWorkBuddyOutputTest(t, "/v1/chat/completions")
			o.onSuccess(func(time.Duration) { t.Error("unconfirmed stream produced a success sample") })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n"
			if err := upstream.Stream(o.chatWriter(httptest.NewRecorder(), false), strings.NewReader(frame+tc.end)); err != nil {
				t.Fatal(err)
			}
			if o.firstKind != "text" || o.terminal != "completed" {
				t.Fatalf("first=%q terminal=%q", o.firstKind, o.terminal)
			}
			if tc.canceled {
				cancel()
			}
			o.log(ctx)
		})
	}
}

func runWorkBuddyOutputEvent(t *testing.T, sink upstream.ChatEventSink, frame string) {
	t.Helper()
	var event upstream.ChatEvent
	if frame == "[DONE]" {
		event.Kind = upstream.ChatEnd
	} else if err := json.Unmarshal([]byte(frame), &event.Frame); err != nil {
		t.Fatal(err)
	}
	if err := sink.WriteChatEvent(event); err != nil {
		t.Fatal(err)
	}
}

func TestWorkBuddyOutputConvertedToolAfterBuffering(t *testing.T) {
	for _, tc := range []struct{ path, terminal string }{
		{"/v1/responses", "response.completed"},
		{"/v1/messages", "message_stop"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			o := newWorkBuddyOutputTest(t, tc.path)
			dst := httptest.NewRecorder()
			var w http.ResponseWriter
			var finish func()
			if tc.path == "/v1/messages" {
				sw := newAnthropicStream(dst, "glm-5.2")
				w, finish = sw, func() {
					if !sw.finish() {
						t.Fatal("valid tool stream did not finish")
					}
				}
			} else {
				w, finish = &responsesStreamWriter{header: make(http.Header), dst: dst}, func() {}
			}
			sink := o.chatWriter(w, false).(upstream.ChatEventSink)
			runWorkBuddyOutputEvent(t, sink, `{"id":"test","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_test","function":{"name":"lookup","arguments":"{}"}}]}}]}`)
			if o.firstKind != "" || strings.Contains(dst.Body.String(), "lookup") {
				t.Fatal("buffered tool was counted before it reached the client")
			}
			runWorkBuddyOutputEvent(t, sink, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			runWorkBuddyOutputEvent(t, sink, "[DONE]")
			finish()
			if o.firstKind != "tool" || o.terminal != "completed" || o.upstreamDone != "explicit" || !strings.Contains(dst.Body.String(), "event: "+tc.terminal) {
				t.Fatalf("first=%q terminal=%q upstream=%q wire=%s", o.firstKind, o.terminal, o.upstreamDone, dst.Body)
			}
		})
	}
}

func TestWorkBuddyOutputConvertedThinking(t *testing.T) {
	for _, tc := range []struct{ path, kind string }{
		{"/v1/responses", "reasoning"},
		{"/v1/messages", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			o := newWorkBuddyOutputTest(t, tc.path)
			dst := httptest.NewRecorder()
			var w http.ResponseWriter
			if tc.path == "/v1/messages" {
				w = newAnthropicStream(dst, "glm-5.2")
			} else {
				w = &responsesStreamWriter{header: make(http.Header), dst: dst}
			}
			sink := o.chatWriter(w, false).(upstream.ChatEventSink)
			runWorkBuddyOutputEvent(t, sink, `{"id":"test","choices":[{"delta":{"role":"assistant"}}]}`)
			runWorkBuddyOutputEvent(t, sink, `{"usage":{"prompt_tokens":6},"choices":[{"delta":{"content":" "}}]}`)
			if o.firstKind != "" {
				t.Fatalf("empty frame counted as %q", o.firstKind)
			}
			runWorkBuddyOutputEvent(t, sink, `{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`)
			if o.firstKind != tc.kind {
				t.Fatalf("thinking should have produced %q, got %q", tc.kind, o.firstKind)
			}
		})
	}
}

func TestWorkBuddyOutputToolNeedsCompleteArguments(t *testing.T) {
	for _, tc := range []struct {
		name, lastArgs, index, kind string
	}{
		{name: "complete", lastArgs: `"}"`, index: "0", kind: "tool"},
		{name: "unfinished arguments", lastArgs: `""`, index: "0", kind: "text"},
		{name: "fractional index", lastArgs: `"}"`, index: "0.5", kind: "text"},
		{name: "negative index", lastArgs: `"}"`, index: "-1", kind: "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, raw := range []bool{false, true} {
				o := newWorkBuddyOutputTest(t, "/v1/chat/completions")
				w := o.chatWriter(httptest.NewRecorder(), raw)
				frames := []string{
					`{"choices":[{"delta":{"tool_calls":[{"index":INDEX,"id":"call_test","function":{"name":"look","arguments":"{"}}]}}]}`,
					`{"choices":[{"delta":{"tool_calls":[{"index":INDEX,"function":{"name":"up","arguments":ARGS}}]}}]}`,
					`{"choices":[{"delta":{"content":"actual text"},"finish_reason":"tool_calls"}]}`,
				}
				var wire strings.Builder
				for _, frame := range frames {
					wire.WriteString("data: " + strings.NewReplacer("INDEX", tc.index, "ARGS", tc.lastArgs).Replace(frame) + "\n\n")
				}
				wire.WriteString("data: [DONE]\n\n")
				// Raw chunks provide distinct delivery timestamps for the tool
				// and the later body. The tool is flushed once its finish
				// confirms it; the body is sent on the original final flush.
				if raw && tc.kind == "tool" {
					rawFrames := strings.SplitAfter(wire.String(), "\n\n")
					toolFinish := "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n"
					reader := &workBuddyRawTestReader{chunks: []string{rawFrames[0], rawFrames[1], toolFinish, rawFrames[2], rawFrames[3]}, onRead: func(int) {}}
					if err := upstream.StreamRaw(w, reader); err != nil {
						t.Fatal(err)
					}
				} else {
					_ = upstream.StreamWithOptions(w, strings.NewReader(wire.String()), raw)
				}
				if o.firstKind != tc.kind {
					t.Errorf("raw=%v first=%q, want %q", raw, o.firstKind, tc.kind)
				}
			}
		})
	}
}

func TestWorkBuddyOutputResponsesInvalidToolDoesNotHideText(t *testing.T) {
	o := newWorkBuddyOutputTest(t, "/v1/responses")
	w := &responsesStreamWriter{header: make(http.Header), dst: httptest.NewRecorder()}
	sink := o.chatWriter(w, false).(upstream.ChatEventSink)
	runWorkBuddyOutputEvent(t, sink, `{"id":"test","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_test","function":{"name":"lookup","arguments":"{"}}]}}]}`)
	runWorkBuddyOutputEvent(t, sink, `{"choices":[{"delta":{"content":"still visible"},"finish_reason":"tool_calls"}]}`)
	runWorkBuddyOutputEvent(t, sink, "[DONE]")
	if o.firstKind != "text" || !o.badTools {
		t.Fatalf("first=%q bad_tools=%v", o.firstKind, o.badTools)
	}
}

func TestWorkBuddyOutputNoHistoryForUnsuccessfulFinish(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, tc := range []struct{ reason, state string }{
			{"", ""}, {"error", "failed"}, {"content_filter", "refused"}, {"length", "incomplete"},
		} {
			t.Run(path+"/"+tc.reason, func(t *testing.T) {
				o := newWorkBuddyOutputTest(t, path)
				o.onSuccess(func(time.Duration) { t.Error("unsuccessful finish produced a history sample") })
				wire := "data: {\"id\":\"test\",\"choices\":[{\"delta\":{\"content\":\"visible\"},\"finish_reason\":\"" + tc.reason + "\"}]}\n\ndata: [DONE]\n\n"
				dst := httptest.NewRecorder()
				var w http.ResponseWriter = dst
				var messages *anthropicStream
				if path == "/v1/responses" {
					w = &responsesStreamWriter{header: make(http.Header), dst: dst}
				} else if path == "/v1/messages" {
					messages = newAnthropicStream(dst, "glm-5.2")
					w = messages
				}
				if err := upstream.Stream(o.chatWriter(w, false), strings.NewReader(wire)); err != nil {
					t.Fatal(err)
				}
				if messages != nil {
					messages.finish()
				}
				o.log(context.Background())
				if o.firstKind != "text" || o.sourceFinish != tc.state {
					t.Fatalf("first=%q source_finish=%q", o.firstKind, o.sourceFinish)
				}
			})
		}
	}
}

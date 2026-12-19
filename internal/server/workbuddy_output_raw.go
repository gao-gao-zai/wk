package server

import (
	"bytes"
	"encoding/json"

	"workbuddy2api/internal/upstream"
)

const workBuddyRawFrameLimit = 1 << 20

// Raw streams keep their original bytes. The observer
// retains only a bounded partial event between writes and classifies it when
// the terminating blank line has been accepted by the HTTP writer.
type workBuddyRawStream struct {
	chat          *workBuddyChatWriter
	line, data    []byte
	skipLF        bool
	overlongLine  bool
	overlongEvent bool
	failureEvent  bool
}

func (s *workBuddyRawStream) consume(p []byte) {
	for len(p) > 0 {
		if s.skipLF {
			s.skipLF = false
			if p[0] == '\n' {
				p = p[1:]
				continue
			}
		}
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			s.appendLine(p)
			return
		}
		line := p[:i]
		if len(s.line) != 0 {
			s.appendLine(line)
			line = s.line
		}
		if s.overlongLine {
			s.overlongEvent = true
		} else if len(line) <= workBuddyRawFrameLimit {
			s.consumeLine(line)
		} else {
			s.overlongEvent = true
		}
		s.line, s.overlongLine = reuseWorkBuddyRawBuffer(s.line), false
		s.skipLF = p[i] == '\r'
		p = p[i+1:]
	}
}

func (s *workBuddyRawStream) appendLine(p []byte) {
	if s.overlongLine || len(s.line)+len(p) > workBuddyRawFrameLimit {
		s.line, s.overlongLine = nil, true
		return
	}
	s.line = append(s.line, p...)
}

func (s *workBuddyRawStream) consumeLine(line []byte) {
	switch {
	case len(line) == 0:
		if !s.overlongEvent {
			s.classify(bytes.TrimSpace(s.data))
		}
		s.data = reuseWorkBuddyRawBuffer(s.data)
		s.overlongEvent, s.failureEvent = false, false
	case bytes.HasPrefix(line, []byte("event:")):
		typ := bytes.TrimSpace(line[len("event:"):])
		s.failureEvent = bytes.Equal(typ, []byte("error")) || bytes.Equal(typ, []byte("response.failed"))
	case bytes.HasPrefix(line, []byte("data:")) && !s.overlongEvent:
		value := line[len("data:"):]
		if len(s.data)+len(value)+1 > workBuddyRawFrameLimit {
			s.data, s.overlongEvent = nil, true
		} else {
			s.data = append(s.data, value...)
			s.data = append(s.data, '\n')
		}
	}
}

func (s *workBuddyRawStream) classify(raw []byte) {
	if len(raw) == 0 {
		return
	}
	if s.failureEvent {
		s.chat.queue(workBuddyOutputEvent{terminal: "failed"})
		return
	}
	if bytes.Equal(raw, []byte("[DONE]")) {
		s.chat.queue(s.chat.classify(upstream.ChatEvent{Kind: upstream.ChatEnd}))
		return
	}
	if upstream.BusinessCode(raw) != 0 {
		s.chat.queue(workBuddyOutputEvent{terminal: "failed"})
		return
	}
	// Subsequent body text cannot change the first output. Keep observing
	// finish reasons, tool completion and stream errors.
	if (!s.chat.output.awaitingFirst() || s.chat.pending.kind != "") &&
		!bytes.Contains(raw, []byte(`"error"`)) &&
		!bytes.Contains(raw, []byte(`"tool_calls"`)) &&
		!bytes.Contains(raw, []byte(`"function_call"`)) &&
		!workBuddyRawHasFinish(raw) {
		return
	}
	var frame map[string]any
	if json.Unmarshal(raw, &frame) != nil {
		return
	}
	if frame["error"] != nil || frame["type"] == "error" {
		s.chat.queue(workBuddyOutputEvent{terminal: "failed"})
		return
	}
	s.chat.queue(s.chat.classify(upstream.ChatEvent{Kind: upstream.ChatFrame, Frame: frame}))
}

func workBuddyRawHasFinish(raw []byte) bool {
	const field = `"finish_reason"`
	for {
		i := bytes.Index(raw, []byte(field))
		if i < 0 {
			return false
		}
		raw = raw[i+len(field):]
		value := bytes.TrimLeft(raw, " \r\n\t")
		if len(value) != 0 && value[0] == ':' {
			value = bytes.TrimLeft(value[1:], " \r\n\t")
			if len(value) > 1 && value[0] == '"' && value[1] != '"' {
				return true
			}
		}
	}
}

func reuseWorkBuddyRawBuffer(p []byte) []byte {
	if cap(p) > 32<<10 {
		return nil
	}
	return p[:0]
}

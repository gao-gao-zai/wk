package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"workbuddy2api/internal/upstream"
)

const maxRestrictionFrameBytes = 1 << 20

type replayedChatBody struct {
	io.Reader
	closer io.Closer
}

func (r *replayedChatBody) Close() error { return r.closer.Close() }

type chatReadError struct{ err error }

func (r *chatReadError) Read([]byte) (int, error) { return 0, r.err }

// inspectFirstChatRestriction checks the first SSE line or a bounded JSON body
// before committing downstream headers. SSE heartbeat/blank/event lines are
// immediately replayed. Only JSON responses may wait beyond their first line.
// All consumed bytes and read errors are replayed when no denial is found.
func inspectFirstChatRestriction(body io.ReadCloser, contentType string) (io.ReadCloser, []byte) {
	return inspectFirstWorkBuddyResponse(body, contentType, workBuddyModelLimitObservation{})
}

func inspectFirstWorkBuddyResponse(body io.ReadCloser, contentType string, modelLimit workBuddyModelLimitObservation) (io.ReadCloser, []byte) {
	// Bound the underlying reader, including bufio's read-ahead. Replay joins
	// the original body again after this budget, so oversized input is intact.
	br := bufio.NewReader(io.LimitReader(body, maxRestrictionFrameBytes+1))
	prefix := make([]byte, 0, 4096)
	for len(prefix) <= maxRestrictionFrameBytes {
		part, err := br.ReadSlice('\n')
		prefix = append(prefix, part...)
		if len(prefix) > maxRestrictionFrameBytes {
			if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
				return &replayedChatBody{Reader: io.MultiReader(bytes.NewReader(prefix), &chatReadError{err}), closer: body}, nil
			}
			break
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		trimmed := bytes.TrimSpace(prefix)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[5:])
			if upstream.IsAccountRestriction(string(payload)) {
				return body, append([]byte(nil), payload...)
			}
		} else if (len(trimmed) > 0 && trimmed[0] == '{') || (len(trimmed) == 0 && jsonChatContentType(contentType)) {
			// A JSON envelope may have indentation or leading whitespace.
			// Read at most one byte beyond the classification limit, retaining
			// that byte and the original read error for lossless replay.
			if err == nil && !json.Valid(trimmed) {
				var rest []byte
				rest, err = io.ReadAll(io.LimitReader(br, int64(maxRestrictionFrameBytes-len(prefix)+1)))
				prefix = append(prefix, rest...)
				trimmed = bytes.TrimSpace(prefix)
			}
			if len(prefix) <= maxRestrictionFrameBytes {
				modelLimit.observe(trimmed, false)
				if upstream.IsAccountRestriction(string(trimmed)) {
					return body, append([]byte(nil), trimmed...)
				}
			}
		}
		if err != nil && err != io.EOF {
			return &replayedChatBody{Reader: io.MultiReader(bytes.NewReader(prefix), &chatReadError{err}), closer: body}, nil
		}
		break
	}
	return &replayedChatBody{Reader: io.MultiReader(bytes.NewReader(prefix), br, body), closer: body}, nil
}

func jsonChatContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
}

// chatRestrictionReader observes later SSE denials, including fragmented and
// final unterminated lines. A denial is terminal even in raw passthrough mode;
// bytes belonging to subsequent content are never returned downstream.
type chatRestrictionReader struct {
	io.ReadCloser
	line     []byte
	oversize bool
	terminal error
	pending  []byte // finish the denial event before exposing its terminal error
	finished bool
	denied   func(string)
}

func (r *chatRestrictionReader) inspectLine() bool {
	if r.oversize {
		return false
	}
	line := bytes.TrimSpace(r.line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	payload := bytes.TrimSpace(line[5:])
	if !upstream.IsAccountRestriction(string(payload)) {
		if bytes.Equal(payload, []byte("[DONE]")) || upstream.BusinessCode(payload) != 0 {
			r.finished = true
		} else {
			var envelope map[string]json.RawMessage
			if json.Unmarshal(payload, &envelope) == nil && len(envelope["error"]) > 0 && !bytes.Equal(bytes.TrimSpace(envelope["error"]), []byte("null")) {
				r.finished = true
			}
		}
		return false
	}
	r.terminal = &upstream.Error{Kind: upstream.ErrAccountDisabled, Code: 11140, Status: http.StatusForbidden, Msg: "upstream account restricted during stream"}
	if r.denied != nil {
		r.denied(string(payload))
		r.denied = nil
	}
	return true
}

func (r *chatRestrictionReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	n, err := r.ReadCloser.Read(p)
	if r.finished {
		return n, err
	}
	for index, b := range p[:n] {
		if b == '\n' {
			if r.inspectLine() {
				// Stop without reading any subsequent upstream content, but
				// preserve a dispatchable SSE event in raw passthrough mode.
				r.pending = []byte("\n")
				if bytes.HasSuffix(r.line, []byte("\r")) {
					r.pending = []byte("\r\n")
				}
				return index + 1, nil
			}
			if r.finished {
				return n, err
			}
			r.line = r.line[:0]
			r.oversize = false
		} else if !r.oversize {
			if len(r.line) >= maxRestrictionFrameBytes {
				r.line = nil
				r.oversize = true
			} else {
				r.line = append(r.line, b)
			}
		}
	}
	if err != nil && r.inspectLine() {
		r.pending = []byte("\n\n")
		return n, nil
	}
	return n, err
}

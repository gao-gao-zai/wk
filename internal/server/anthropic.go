package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

// withAnthropicAuth accepts the SDK's x-api-key as well as the normal Bearer
// credential, and uses exactly the same group scope as the Chat endpoint.
func (h *Handler) withAnthropicAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" && r.Header.Get("x-api-key") != "" {
			r = r.Clone(r.Context())
			r.Header = r.Header.Clone()
			r.Header.Set("Authorization", "Bearer "+r.Header.Get("x-api-key"))
		}
		scope, ok := h.resolveScope(r)
		if !ok && h.frontendSession(r) {
			scope, ok = requestScope{kind: "admin"}, true
		}
		if !ok {
			anthropicError(w, 401, "authentication_error", "missing or invalid API key")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
		h.observeClientRequest(next, w, r)
	}
}

func anthropicError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": message}})
}

func (h *Handler) anthropicEnabled() bool {
	h.featuresMu.RLock()
	defer h.featuresMu.RUnlock()
	return h.anthropicAPI
}

func (h *Handler) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	if !h.anthropicEnabled() {
		anthropicError(w, 404, "not_found_error", "Anthropic Messages API is disabled")
		return
	}
	body, large, err := h.readRequestBody(r)
	if large {
		anthropicError(w, 413, "invalid_request_error", "request body exceeds configured limit")
		return
	}
	if err != nil {
		anthropicError(w, 400, "invalid_request_error", err.Error())
		return
	}
	h.featuresMu.RLock()
	allowStrictDowngrade := h.anthropicStrictDowngrade
	h.featuresMu.RUnlock()
	doc, stream, model, err := anthropicChatDocument(body, allowStrictDowngrade, h.providers().names)
	if err != nil {
		anthropicError(w, 400, "invalid_request_error", err.Error())
		return
	}
	if err := validateImagePartsDoc(doc); err != nil {
		anthropicError(w, 400, "invalid_request_error", err.Error())
		return
	}
	chat, err := json.Marshal(doc)
	if err != nil {
		anthropicError(w, 400, "invalid_request_error", "cannot encode chat request")
		return
	}
	if len(chat) > h.currentMaxRequestBody() {
		anthropicError(w, 413, "invalid_request_error", "converted request body exceeds configured limit")
		return
	}
	req, affinity := withAnthropicAffinity(convertedChatRequest(r))
	delivered := false
	defer func() { affinity.complete(req.Context(), delivered) }()
	req.Body = io.NopCloser(bytes.NewReader(chat))
	req.ContentLength = int64(len(chat))
	req.Header = r.Header.Clone()
	// Chat passthrough may emit a vendor-specific wire format; always normalize it.
	req.Header.Set("X-WorkBuddy-Passthrough", "false")
	if !stream {
		rec := newConvertedChatResponse()
		h.dispatchProviderChat(rec, req, chat, doc)
		copyAnthropicHeaders(w.Header(), rec.Header())
		if rec.code() < 200 || rec.code() >= 300 {
			anthropicChatError(w, rec.code(), rec.body.Bytes())
			return
		}
		value, ok := rec.aggregate()
		if !ok {
			anthropicError(w, 502, "api_error", "invalid upstream response")
			return
		}
		result, err := anthropicResponse(value, model)
		if err != nil {
			anthropicError(w, 502, "api_error", err.Error())
			return
		}
		raw, err := json.Marshal(result)
		if err != nil {
			anthropicError(w, 502, "api_error", "invalid converted response")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusOK)
		n, err := w.Write(raw)
		delivered = err == nil && n == len(raw)
		// A short JSON write can still be buffered by net/http. Flush it
		// before publishing a pending switch, when the writer supports it.
		if delivered && affinity.finishSwitch != nil {
			err := http.NewResponseController(w).Flush()
			delivered = err == nil || errors.Is(err, http.ErrNotSupported)
		}
		recordTerminal(r, delivered)
		return
	}
	sw := newAnthropicStream(w, model)
	stopHeartbeat := sw.heartbeat(r.Context(), 10*time.Second)
	defer stopHeartbeat()
	h.dispatchProviderChat(sw, req, chat, doc)
	stopHeartbeat()
	delivered = sw.finish()
	recordTerminal(r, delivered)
}

// Preserve tracing and proxy headers without copying Chat's content type.
func copyAnthropicHeaders(dst, src http.Header) {
	for key, values := range src {
		switch http.CanonicalHeaderKey(key) {
		case "Content-Type", "Content-Length", "X-Workbuddy-Passthrough":
			continue
		}
		dst[key] = append([]string(nil), values...)
	}
}

func anthropicChatError(w http.ResponseWriter, status int, data []byte) {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &v)
	msg := v.Error.Message
	if msg == "" {
		msg = http.StatusText(status)
	}
	kind := "api_error"
	switch status {
	case 400, 413:
		kind = "invalid_request_error"
	case 401:
		kind = "authentication_error"
	case 403:
		kind = "permission_error"
	case 404:
		kind = "not_found_error"
	case 429:
		kind = "rate_limit_error"
	case 503:
		kind = "overloaded_error"
	}
	anthropicError(w, status, kind, msg)
}

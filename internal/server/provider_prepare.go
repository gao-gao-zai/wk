package server

import (
	"bytes"
	"encoding/json"
	"net/http"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/providers/codearts"
	rc "workbuddy2api/internal/providers/raccoon"
	workbuddy "workbuddy2api/internal/providers/workbuddy"
	"workbuddy2api/internal/upstream"
)

// Preparation runs after the Chat statistic and session are established, before
// lease acquisition. Callers keep their historical error and logging policies.
func prepareWorkBuddyRequest(h *Handler, doc map[string]any, r *http.Request, resolved requestSession) (providerPrepared, error) {
	var raw []byte
	var err error
	if h.cfg.PromptGuard == nil {
		// Preserve the client's configured legacy RewriteSystem callback.
		raw, err = h.cfg.Upstream.PrepareChatBody(doc)
	} else {
		raw, err = (workbuddy.Adapter{Client: h.cfg.Upstream}).Prepare(doc, func(out map[string]any) error {
			return h.cfg.PromptGuard.ApplyIdentity(out, resolved.Identity, resolved.LegacyPrompt)
		})
	}
	return providerPrepared{Body: raw, Document: doc}, err
}

func normalizeRaccoonTranscript(doc map[string]any) error {
	messages, ok := doc["messages"].([]any)
	if !ok || len(messages) == 0 {
		return rc.Fail(400, "invalid_messages")
	}
	normalized, err := upstream.NormalizeChatTools(messages)
	if err != nil {
		return rc.Fail(400, "invalid_tool_history")
	}
	doc["messages"] = normalized
	return nil
}

func prepareRaccoonRequest(h *Handler, doc map[string]any, _ *http.Request, resolved requestSession) (providerPrepared, error) {
	if h.cfg.PromptGuard != nil {
		if err := h.cfg.PromptGuard.ApplyIdentity(doc, resolved.Identity, resolved.LegacyPrompt); err != nil {
			return providerPrepared{}, rc.Fail(400, "invalid_request")
		}
	}
	// Keep the admission capture bytes; the native client later removes gateway
	// metadata and changes only its native model/stream wire fields.
	raw, _ := json.Marshal(doc)
	return providerPrepared{Body: raw, Document: doc}, nil
}

func prepareCodeArtsRequest(h *Handler, doc map[string]any, _ *http.Request, resolved requestSession) (providerPrepared, error) {
	// Clone before prompt rewriting. WorkBuddy aliases, reasoning injection and
	// tool normalizers must never run on this transcript.
	raw, err := json.Marshal(doc)
	if err != nil {
		return providerPrepared{}, codeartsruntime.ErrModels
	}
	var outbound map[string]any
	// Clone with exact numbers for tool schemas (e.g. 64-bit enum IDs).
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&outbound) != nil {
		return providerPrepared{}, codeartsruntime.ErrModels
	}
	// The CodeArts validator expects n as a native scalar (only n=1 is supported).
	if n, ok := doc["n"]; ok {
		outbound["n"] = n
	}
	if h.cfg.PromptGuard != nil {
		if err = h.cfg.PromptGuard.ApplyIdentity(outbound, resolved.Identity, resolved.LegacyPrompt); err != nil {
			return providerPrepared{}, codeartsruntime.ErrModels
		}
	}
	messages, err := json.Marshal(outbound["messages"])
	if err != nil {
		return providerPrepared{}, codeartsruntime.ErrModels
	}
	messages, err = codearts.NormalizeMessages(messages)
	if err != nil {
		return providerPrepared{}, err
	}
	outbound["messages"] = json.RawMessage(messages)
	if err = codeartsruntime.ValidateChatRequest(outbound); err != nil {
		return providerPrepared{}, err
	}
	normalized, _ := json.Marshal(outbound)
	return providerPrepared{Body: normalized, Document: outbound}, nil
}

func codeArtsUnsupportedInput() error {
	return &codearts.Error{Kind: codearts.KindInvalidRequest, Code: "codearts_unsupported_content", Scope: codearts.ScopeRequest, Action: codearts.ActionFixRequest}
}

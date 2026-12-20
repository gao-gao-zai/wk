package workbuddy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/upstream"
)

// ResponseClass interprets provider semantics without performing penalties,
// rotation or settlement. Those actions remain owned by the execution path.
type ResponseClass struct {
	Delivery           accountpolicy.Delivery
	AllowsRetry        bool
	Kind               upstream.ErrKind
	WAF                bool
	AccountRestriction bool
	CreditExhausted    bool // unambiguous refusal, stronger than the cooldown heuristic
}

func ClassifyResponse(status int, body []byte) ResponseClass {
	kind := upstream.Classify(status, string(body))
	if kind == upstream.ErrRiskFlag && upstream.BusinessCode(body) != 11140 {
		kind = upstream.ErrClient
	}
	waf := upstream.IsWAFBlock(status, body)
	delivery, retry := replayEvidence(status, body, kind, waf)
	restricted := upstream.IsAccountRestriction(string(body))
	exhausted := (status == http.StatusTooManyRequests || status == http.StatusPaymentRequired) &&
		(kind == upstream.ErrHardCredit || kind == upstream.ErrSoftRate) &&
		delivery == accountpolicy.Refused && retry && !waf && !restricted &&
		upstream.BusinessCode(body) == 14018 && unambiguousCreditRefusal(body, 8) && !upstream.HasRestrictionWarning(body)
	if exhausted {
		// An indented or quoted nested code can miss the legacy substring match.
		kind = upstream.ErrHardCredit
	}
	return ResponseClass{Kind: kind, WAF: waf, Delivery: delivery, AllowsRetry: retry, AccountRestriction: restricted, CreditExhausted: exhausted}
}

// BusinessCode validates the JSON and finds the first provider code. Inspect
// all envelope branches before relaxing a pin. A map alone would silently
// discard duplicate keys, including conflicting codes or billing evidence.
func unambiguousCreditRefusal(body []byte, depth int) bool {
	d := json.NewDecoder(bytes.NewReader(body))
	if start, err := d.Token(); err != nil || start != json.Delim('{') || depth == 0 {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		var raw json.RawMessage
		if err != nil || d.Decode(&raw) != nil {
			return false
		}
		name := strings.ToLower(key.(string))
		if seen[name] {
			return false
		}
		seen[name] = true
		switch name {
		case "usage", "credit", "credits", "credits_consumed", "choices":
			return false
		case "code":
			var code json.Number
			if json.Unmarshal(raw, &code) != nil {
				return false
			}
			switch code.String() {
			case "14018", "0", "402", "429":
			default:
				return false
			}
		case "type":
			var typ string
			if json.Unmarshal(raw, &typ) != nil || invalidRequestType(typ) {
				return false
			}
		case "data", "error", "response":
			if !unambiguousCreditRefusal(raw, depth-1) {
				return false
			}
		}
	}
	return true
}

func invalidRequestType(text string) bool {
	switch text {
	case "invalid_request", "invalid_request_error", "invalid_messages", "invalid_tool_history":
		return true
	}
	return false
}

// Classification is not delivery evidence: a gateway 503 can quote a billing
// error after dispatch. Only bounded, explicit pre-execution refusals replay.
func replayEvidence(status int, body []byte, kind upstream.ErrKind, waf bool) (accountpolicy.Delivery, bool) {
	if status >= 500 {
		return accountpolicy.Uncertain, false
	}
	if waf {
		lower := strings.ToLower(string(body))
		if strings.Contains(lower, "<html") && (strings.Contains(lower, "forbidden") || strings.Contains(lower, "access denied")) {
			return accountpolicy.Refused, true
		}
		return accountpolicy.Uncertain, false
	}
	if kind == upstream.ErrAccountDisabled {
		return accountpolicy.Refused, false
	}
	code := upstream.BusinessCode(body)
	if status >= 400 && status < 500 && workBuddyRequestRefused(body, code) {
		return accountpolicy.Refused, false
	}
	explicit := status == http.StatusUnauthorized || status == http.StatusPaymentRequired
	if status >= 400 && status < 500 {
		switch code {
		case 6004, 14018, 12153, 11140:
			explicit = true
		}
	}
	if !explicit {
		return accountpolicy.Uncertain, false
	}
	return accountpolicy.Refused, kind != upstream.ErrClient && kind != upstream.ErrAccountDisabled
}

func workBuddyRequestRefused(body []byte, code int) bool {
	switch code {
	case 11128, 11101, 11148:
		return true
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	var rejected func(map[string]json.RawMessage, int) bool
	rejected = func(node map[string]json.RawMessage, depth int) bool {
		if depth == 0 {
			return false
		}
		for _, key := range []string{"code", "type"} {
			var text string
			if json.Unmarshal(node[key], &text) == nil && invalidRequestType(text) {
				return true
			}
		}
		var nested map[string]json.RawMessage
		return json.Unmarshal(node["error"], &nested) == nil && rejected(nested, depth-1)
	}
	return rejected(envelope, 4)
}

package upstream

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// ClassifyAccountRestriction handles the distinct meanings of code 11140
// before broad keyword rules run. Only provider envelope fields participate;
// assistant content and tool arguments must never disable an account.
func ClassifyAccountRestriction(status int, body string) (ErrKind, bool) {
	code := BusinessCode([]byte(body))
	if code == 11128 {
		return ErrClient, true
	}
	if code != 11140 {
		// Legacy keyword fallbacks must not turn another JSON business
		// rejection into an account risk strike merely because its message
		// repeats request-illegal/content-review wording.
		if status == http.StatusForbidden {
			text := restrictionEnvelopeText([]byte(body))
			for _, marker := range riskFlagMarkers {
				if strings.Contains(text, marker) {
					return ErrClient, true
				}
			}
		}
		return ErrNone, false
	}
	text := restrictionEnvelopeText([]byte(body))
	if strings.Contains(text, "model provider is rate-limiting requests") ||
		strings.Contains(text, "model provider is rate limiting requests") {
		return ErrSoftRate, true
	}
	if accountRestrictionText(text) {
		return ErrAccountDisabled, true
	}
	// An unexplained 11140 keeps the existing strike policy. A successful HTTP
	// envelope without an explicit restriction retains its previous treatment.
	if status == http.StatusForbidden {
		return ErrRiskFlag, true
	}
	return ErrNone, false
}

// IsAccountRestriction is the cross-account gate signal, deliberately narrower
// than ErrAccountDisabled (which also covers unrelated disabled credentials).
func IsAccountRestriction(body string) bool {
	kind, ok := ClassifyAccountRestriction(http.StatusForbidden, body)
	return ok && kind == ErrAccountDisabled
}

// HasRestrictionWarning vetoes a credit-based retry on contradictory
// wording. Text alone is never grounds for disabling the account.
func HasRestrictionWarning(body []byte) bool {
	return accountRestrictionText(restrictionEnvelopeText(body))
}

func accountRestrictionText(text string) bool {
	if strings.Contains(text, "request illegal") ||
		strings.Contains(text, "账号存在异常行为") || strings.Contains(text, "账户存在异常行为") {
		return true
	}
	if strings.Contains(text, "unusual activity") && strings.Contains(text, "account") &&
		(strings.Contains(text, "restrict") || strings.Contains(text, "disable") ||
			strings.Contains(text, "suspend") || strings.Contains(text, "block")) {
		return true
	}
	return (strings.Contains(text, "账号") || strings.Contains(text, "账户")) &&
		(strings.Contains(text, "异常行为") || strings.Contains(text, "异常活动")) &&
		(strings.Contains(text, "限制") || strings.Contains(text, "禁用") || strings.Contains(text, "封禁"))
}

func restrictionEnvelopeText(raw []byte) string {
	if len(raw) > 1<<20 {
		return ""
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil {
		return ""
	}
	var out strings.Builder
	var walk func(map[string]json.RawMessage, int)
	walk = func(node map[string]json.RawMessage, depth int) {
		if depth == 0 {
			return
		}
		for _, key := range []string{"msg", "message", "displayMsg", "display_msg", "detail", "error_description"} {
			var text string
			if json.Unmarshal(node[key], &text) == nil {
				out.WriteString(strings.ToLower(text))
				out.WriteByte('\n')
				continue
			}
			// displayMsg contains language variants rather than arbitrary data.
			if key == "displayMsg" || key == "display_msg" {
				var variants map[string]string
				if json.Unmarshal(node[key], &variants) == nil {
					for _, text := range variants {
						out.WriteString(strings.ToLower(text))
						out.WriteByte('\n')
					}
				}
			}
		}
		for _, key := range []string{"data", "error", "response"} {
			var child map[string]json.RawMessage
			if json.Unmarshal(node[key], &child) == nil {
				walk(child, depth-1)
			}
		}
	}
	walk(root, 8)
	return out.String()
}

// IsWAFBlock recognizes an unstructured HTTP 403, never a business JSON
// response. Malformed object/array bodies are also excluded: a truncated
// provider envelope is insufficient evidence of a shared egress block.
func IsWAFBlock(status int, body []byte) bool {
	if status != http.StatusForbidden {
		return false
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return true
	}
	if json.Valid(body) || body[0] == '{' || body[0] == '[' || bytes.HasPrefix(body, []byte("data:")) {
		return false
	}
	return true
}

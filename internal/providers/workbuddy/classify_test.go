package workbuddy

import (
	"testing"
	"workbuddy2api/internal/upstream"
)

func TestResponseClassKeepsDeterministicAndWAFBoundaries(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		kind   upstream.ErrKind
		waf    bool
	}{
		{400, `{"code":11128,"message":"request illegal"}`, upstream.ErrClient, false},
		{403, `{"code":11140,"message":"request illegal"}`, upstream.ErrAccountDisabled, false},
		{403, `{"code":11140,"message":"content review failed"}`, upstream.ErrRiskFlag, false},
		{403, `{"code":11141,"message":"request illegal"}`, upstream.ErrClient, false},
		{403, `<html>blocked by edge</html>`, upstream.ErrClient, true},
		{401, `{"message":"unauthorized"}`, upstream.ErrUnauthorized, false},
	} {
		got := ClassifyResponse(tc.status, []byte(tc.body))
		if got.Kind != tc.kind || got.WAF != tc.waf {
			t.Fatalf("response classification=%+v wanted kind=%v waf=%t", got, tc.kind, tc.waf)
		}
	}
}

func TestConfirmedCreditExhaustion(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{429, `{"error":{"data":{"code":14018,"msg":"额度已用尽"}}}`, true},
		{429, `{"code":429,"error":{"data":{"code": "14018"}}}`, true},
		{402, `{"code":14018}`, true},
		{402, `{"msg":"余额不足"}`, false},
		{429, `{"code":6004,"msg":"额度已用尽"}`, false},
		{429, `{"code":14018,"error":{"code":6004}}`, false},
		{429, `{"code":6004,"code":14018}`, false},
		{429, `{"error":{"code":11140},"error":{"code":14018}}`, false},
		{429, `{"error":{"data":{"code":14018,"usage":{"credit":0}}}}`, false},
		{429, `{"code":14018,"usage":{"credit":2.5}}`, false},
		{429, `{"code":14018,"error":{"type":"invalid_request_error"}}`, false},
		{429, `{"code":14018,"msg":"request illegal"}`, false},
		{429, `{"error":{"code":14018}`, false},
		{503, `{"code":14018}`, false},
		{401, `{"code":14018}`, false},
		{200, `{"code":14018}`, false},
	} {
		got := ClassifyResponse(tc.status, []byte(tc.body))
		if got.CreditExhausted != tc.want || tc.want && (!got.AllowsRetry || got.Kind != upstream.ErrHardCredit) {
			t.Errorf("status=%d body=%s class=%+v want confirmed=%t", tc.status, tc.body, got, tc.want)
		}
	}
}

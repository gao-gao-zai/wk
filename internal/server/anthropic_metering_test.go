package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/inference"
)

func TestAnthropicMessagesMetering(t *testing.T) {
	first := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n"
	initialCreation := tokenStatsUsageFrame(`{"prompt_tokens":50,"prompt_tokens_details":{"cache_write_tokens":20}}`)
	lateMiss := tokenStatsUsageFrame(`{"prompt_cache_miss_tokens":30}`)
	for _, tc := range []struct {
		name, usage                  string
		input, output, creation, log int64
		credit                       float64
	}{
		{"overflow", tokenStatsUsageFrame(`{"prompt_tokens":100,"completion_tokens":4,"prompt_tokens_details":{"cache_write_tokens":1e400},"credit":0.25}`), 100, 4, 0, 0, 0.25},
		{"decimal", tokenStatsUsageFrame(`{"prompt_tokens":100,"completion_tokens":4,"prompt_tokens_details":{"cache_write_tokens":10.0},"credit":0.25}`), 90, 4, 10, 10, 0.25},
		{"exponent", tokenStatsUsageFrame(`{"prompt_tokens":100,"completion_tokens":4,"prompt_tokens_details":{"cache_write_tokens":1e1},"credit":0.25}`), 90, 4, 10, 10, 0.25},
		{"fractional", tokenStatsUsageFrame(`{"prompt_tokens":100,"completion_tokens":4,"prompt_tokens_details":{"cache_write_tokens":10.5},"credit":0.25}`), 100, 4, 0, 0, 0.25},
		{"late_miss", initialCreation + lateMiss, 30, 0, 20, 20, 0},
		{"creation_zero", initialCreation + tokenStatsUsageFrame(`{"input_tokens_details":{"cache_creation_input_tokens":0}}`) + lateMiss, 50, 0, 0, 0, 0},
		{"miss_only", tokenStatsUsageFrame(`{"prompt_tokens":50,"prompt_cache_miss_tokens":30}`), 50, 0, 0, 30, 0},
		{"invalid_details", initialCreation + tokenStatsUsageFrame(`{"prompt_tokens_details":42,"completion_tokens":4,"credit":0.25}`), 30, 4, 20, 20, 0.25},
	} {
		for _, stream := range []bool{false, true} {
			mode := "sync"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				wire := first + tc.usage + "data: [DONE]\n\n"
				up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, wire, true })
				logs := &captureRequestLogStore{}
				h := newTestHandler(t, Config{
					AnthropicAPI:    true,
					Pool:            testPoolWith(&auth.Auth{UID: "metering-fixture", AccessToken: "fixture-only", ExpiresAt: 9999999999}),
					Upstream:        up,
					RequestLogStore: logs,
				})
				body := `{"model":"glm-5.2","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"stream":` + strconv.FormatBool(stream) + "}"
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
				if rec.Code != http.StatusOK || len(logs.records) != 1 {
					t.Fatalf("status=%d records=%d response=%s", rec.Code, len(logs.records), rec.Body)
				}
				_, usage := anthropicRegressionResult(t, rec, stream)
				if usage["input_tokens"] != float64(tc.input) || usage["output_tokens"] != float64(tc.output) || usage["cache_creation_input_tokens"] != float64(tc.creation) {
					t.Fatalf("unexpected Messages usage: %v", usage)
				}
				row := logs.records[0]
				if row.RequestedOutputTokens != 100 || row.InputTokens != tc.input+tc.creation || row.OutputTokens != tc.output || row.TotalTokens != row.InputTokens+row.OutputTokens || row.CacheWriteTokens != tc.log {
					t.Fatalf("unexpected persisted usage: %+v", row)
				}
				if tc.credit > 0 && (row.CreditSource != "upstream" || row.CreditsConsumed != tc.credit) {
					t.Fatalf("upstream credit was lost: source=%q credit=%v", row.CreditSource, row.CreditsConsumed)
				}
			})
		}
	}
}

func TestChatStatsMalformedUsageDoesNotHideTerminalError(t *testing.T) {
	for _, terminal := range []string{`"error":{"message":"failed"}`, `"code":11128,"msg":"failed"`} {
		wire := `data: {` + terminal + `,"usage":{"prompt_tokens":100,"completion_tokens":4,"prompt_tokens_details":{"cache_write_tokens":1e400},"credit":0.25,"creditsConsumed":{}}}` + "\n\n" +
			tokenStatsUsageFrame(`{"prompt_tokens":999,"completion_tokens":999,"credit":1}`) + "data: [DONE]\n\n"
		stats := newChatStatsReaderSince(strings.NewReader(wire), time.Now())
		returned, err := io.ReadAll(stats)
		if err != nil || string(returned) != wire {
			t.Fatalf("observer changed raw stream: returned=%q err=%v", returned, err)
		}
		input, output, _, _, written, _ := stats.UsageStats()
		credit, known := stats.CreditUsage()
		if stats.rawOutcome() != inference.Failed || input != 100 || output != 4 || written != 0 || !known || credit != 0.25 {
			t.Fatalf("malformed optional usage hid error or accounting: outcome=%v input=%d output=%d written=%d credit=%v known=%v", stats.rawOutcome(), input, output, written, credit, known)
		}
	}
}

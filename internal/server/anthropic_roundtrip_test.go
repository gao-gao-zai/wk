package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

func TestAnthropicMessagesWire(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	transport := up.HTTP.Transport
	var sent string
	up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sent = string(body)
		return transport.RoundTrip(r)
	})
	h := newTestHandler(t, Config{AnthropicAPI: true, Pool: testPoolWith(&auth.Auth{UID: "test", AccessToken: "fake", ExpiresAt: 9999999999}), Upstream: up})
	const request = `{"model":"deepseek-v4.1-flash","max_tokens":64,"thinking":{"type":"disabled"},
		"messages":[{"role":"system","content":"initial"},{"role":"user","content":"start"},{"role":"system","content":"later"}],
		"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}}}}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(request)))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	for _, want := range []string{`"enum":[9007199254740993]`, `"thinking":{"type":"disabled"}`, `"messages":[{"content":"initial","role":"system"},{"content":"start","role":"user"},{"content":"later","role":"system"}]`} {
		if !strings.Contains(sent, want) {
			t.Errorf("missing %s in %s", want, sent)
		}
	}
}

func TestAnthropicReservedToolNames(t *testing.T) {
	const body = `{"model":"MODEL","max_tokens":10,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"NAME","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"NAME"}}`
	for _, name := range []string{"auto", "required", "none"} {
		raw := strings.ReplaceAll(body, "NAME", name)
		for _, model := range []string{"glm-5.2", "codearts/mock", "raccoon/mock"} {
			_, _, _, err := anthropicToChat([]byte(strings.ReplaceAll(raw, "MODEL", model)))
			if (err != nil) != (model == "glm-5.2") {
				t.Fatalf("model=%s name=%s err=%v", model, name, err)
			}
		}
	}
}

func TestAnthropicToolRoundTrip(t *testing.T) {
	const legacy = `data: {"choices":[{"delta":{"function_call":{"name":"lookup","arguments":"{}"}},"finish_reason":"function_call"}]}` + "\n\ndata: [DONE]\n\n"
	const split = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-a","function":{"name":"look","arguments":"{"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"up","arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	repeated := strings.NewReplacer(`"name":"look"`, `"name":"lookup"`, `"name":"up"`, `"name":"lookup"`).Replace(split)
	for _, frames := range []string{legacy, split, repeated} {
		for _, stream := range []bool{false, true} {
			rec := anthropicRegressionRequest(t, frames, stream)
			stop, _ := anthropicRegressionResult(t, rec, stream)
			var tool map[string]any
			if stream {
				for _, line := range strings.Split(rec.Body.String(), "\n") {
					var event struct {
						Block map[string]any `json:"content_block"`
					}
					if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) == nil && event.Block["type"] == "tool_use" {
						tool = event.Block
					}
				}
			} else {
				var message struct{ Content []map[string]any }
				if err := json.Unmarshal(rec.Body.Bytes(), &message); err != nil || len(message.Content) != 1 {
					t.Fatal(rec.Body.String())
				}
				tool = message.Content[0]
			}
			id, _ := tool["id"].(string)
			if stop != "tool_use" || tool["name"] != "lookup" || id == "" || (frames != legacy && id != "call-a") {
				t.Fatalf("stream=%v body=%s", stream, rec.Body)
			}
		}
	}
}

func TestAnthropicCacheWriteCorrection(t *testing.T) {
	frames := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"prompt_tokens_details":{"cache_write_tokens":20}}}` + "\n\n" +
		`data: {"choices":[],"usage":{"completion_tokens":1,"input_tokens_details":{"cache_creation_input_tokens":0}}}` + "\n\ndata: [DONE]\n\n"
	for _, stream := range []bool{false, true} {
		rec := anthropicRegressionRequest(t, frames, stream)
		_, usage := anthropicRegressionResult(t, rec, stream)
		if usage["input_tokens"] != float64(50) || usage["cache_creation_input_tokens"] != float64(0) {
			t.Fatal(usage)
		}
	}
}

func TestAnthropicCacheCounterAliases(t *testing.T) {
	for _, tc := range []struct {
		first, last string
		want        int
	}{
		{`{"prompt_cache_miss_tokens":80}`, `{"cache_creation_input_tokens":0}`, 0},
		{`{"cache_creation_input_tokens":80}`, `{"prompt_tokens_details":{"cache_write_tokens":0}}`, 0},
		{`{"cache_creation_input_tokens":80}`, `{"prompt_tokens_details":{"cache_creation_input_tokens":21}}`, 21},
		{`{"prompt_tokens_details":{"cache_write_tokens":21}}`, `{"input_tokens_details":{"cached_tokens":0}}`, 21},
	} {
		var merged map[string]any
		stats := newChatStatsReaderSince(strings.NewReader(""), time.Now())
		for _, raw := range []string{tc.first, tc.last} {
			var usage map[string]any
			if err := json.Unmarshal([]byte(raw), &usage); err != nil {
				t.Fatal(err)
			}
			merged = upstream.MergeUsage(merged, usage)
			stats.parseSSELine(`data: {"choices":[],"usage":` + raw + "}")
		}
		var st chatStat
		usageStats(map[string]any{"usage": merged}, &st)
		_, _, _, _, writes, _ := stats.UsageStats()
		if st.cacheWrite != tc.want || writes != tc.want {
			t.Fatalf("frames=%+v aggregate=%d stream=%d", tc, st.cacheWrite, writes)
		}
	}
}

func TestAnthropicRejectsMalformedImageAndInvalidToolBatch(t *testing.T) {
	_, _, _, err := anthropicToChat([]byte(`{"model":"m","max_tokens":100,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"not-base64!"}}]}]}`))
	if err == nil {
		t.Fatal("malformed base64 accepted")
	}
	for _, second := range []string{`{"index":1,"id":"a","function":{"name":"second","arguments":"{}"}}`, `{"index":1,"id":"b","function":{"name":"second","arguments":"[]"}}`} {
		wire := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"first","arguments":"{}"}},` + second + `]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
		rec := anthropicRegressionRequest(t, wire, true)
		body := rec.Body.String()
		if !strings.Contains(body, "event: error") || strings.Contains(body, "event: message_stop") || strings.Contains(body, `"type":"tool_use"`) {
			t.Fatal(body)
		}
	}
}

// logging.go 请求级表格日志：每个 /v1/chat/completions 请求结束后打印一行到 stdout。
package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/traffic"
	"workbuddy2api/internal/upstream"
)

// chatSeq 进程级请求序号。
var chatSeq atomic.Int64
var requestIDSeq atomic.Int64

var requestMetrics struct {
	requests, successes, failures          atomic.Int64
	inputTokens, outputTokens, totalTokens atomic.Int64
	cacheRead, cacheWrite, toolCalls       atomic.Int64
	ttfbMillis, ttfbSamples, latencyMillis atomic.Int64
	lastRequestUnix                        atomic.Int64
}

// chatLogEnabled 聊天表格日志总开关。生产恒 true；
// 测试包经 TestMain 置 false 关闭 stdout 噪音，需要断言行输出的测试用 withChatLog 临时开启（R5）。
var chatLogEnabled = true

// CreditPolicy converts token usage to an estimated credit cost when the
// upstream response does not expose an exact credit field.
type CreditPolicy struct {
	InputPer1K       float64
	OutputPer1K      float64
	CachedInputPer1K float64
}

// RequestLog is the persisted request metadata exposed by GET /requests.
// Prompts and response bodies are intentionally excluded.
type RequestLog struct {
	Provider              string  `json:"provider,omitempty"`
	AccountID             string  `json:"account_id,omitempty"`
	NativeModel           string  `json:"native_model,omitempty"`
	UpstreamAttempts      int     `json:"upstream_attempts,omitempty"`
	QueueWaitMillis       int64   `json:"queue_wait_millis,omitempty"`
	CostUnit              string  `json:"cost_unit,omitempty"`
	ID                    string  `json:"id"`
	CreatedAt             int64   `json:"created_at"`
	Route                 string  `json:"route"`
	Model                 string  `json:"model"`
	Mode                  string  `json:"mode"`
	Status                int     `json:"status"`
	AccountUID            string  `json:"account_uid,omitempty"`
	AccountRegion         string  `json:"account_region,omitempty"`
	RequestedOutputTokens int64   `json:"requested_output_tokens"`
	InputTokens           int64   `json:"input_tokens"`
	OutputTokens          int64   `json:"output_tokens"`
	TotalTokens           int64   `json:"total_tokens"`
	CacheReadTokens       int64   `json:"cache_read_tokens"`
	CacheWriteTokens      int64   `json:"cache_write_tokens"`
	ToolCalls             int64   `json:"tool_calls"`
	TTFBMillis            int64   `json:"ttfb_millis"`
	LatencyMillis         int64   `json:"latency_millis"`
	CreditsConsumed       float64 `json:"credits_consumed"`
	CreditSource          string  `json:"credit_source"`
	Passthrough           bool    `json:"passthrough"`
	ErrorCode             string  `json:"error_code,omitempty"`
	ErrorMessage          string  `json:"error_message,omitempty"`
}

// The public model namespace is persisted by both historical database codecs.
// Derive additive metadata from that stable value without rewriting old tables
// or requiring an old overlap binary to understand new columns.
func (r RequestLog) WithProviderMetadata() RequestLog {
	r.Provider, r.NativeModel, r.CostUnit = provider.WorkBuddy, r.Model, "workbuddy_credit"
	if model, err := provider.Parse(r.Model); err == nil {
		r.Provider, r.NativeModel = model.Provider, model.Native
	}
	if r.Provider == provider.CodeArts || r.Provider == provider.Raccoon {
		r.CostUnit = "unknown"
	}
	r.AccountID = r.AccountUID
	if r.Provider == provider.Raccoon {
		r.AccountID = strings.TrimPrefix(r.AccountUID, "raccoon/")
		if r.CreditSource == "upstream" || r.CreditSource == "estimated" {
			r.CostUnit = "raccoon_point"
		}
	}
	return r
}

// RequestLogStore persists and reads request-level metadata.
type RequestLogStore interface {
	RecordRequest(RequestLog) error
	RecentRequests(limit int) ([]RequestLog, error)
}

// RequestLogQueryStore is the optional richer query interface behind the
// request-log console page. When the configured store implements it, the
// /requests endpoint pushes filters (time window, model, status, account…)
// down to the database instead of filtering a recent-rows page in memory.
type RequestLogQueryStore interface {
	QueryRequests(RequestLogFilter) ([]RequestLog, error)
	SummarizeRequests(RequestLogFilter) (RequestSummary, error)
}

// RequestLogFilter mirrors metricsstore.RequestFilter at the HTTP boundary.
// Zero values mean "not filtered".
type RequestLogFilter struct {
	Limit         int
	SinceUnix     int64
	UntilUnix     int64
	Model         string
	Route         string
	AccountUID    string
	Region        string
	Status        int
	Success       *bool
	ErrorCode     string
	ID            string
	TTFBMinMillis int64
	TTFBMaxMillis int64
}

// RequestSummary is the aggregate of every request log matching a filter.
type RequestSummary struct {
	RaccoonPointsUpstream   float64             `json:"raccoon_points_upstream"`
	RaccoonPointsEstimated  float64             `json:"raccoon_points_estimated"`
	RaccoonKnownRequests    int64               `json:"raccoon_known_requests"`
	Requests                int64               `json:"requests"`
	Successes               int64               `json:"successes"`
	Failures                int64               `json:"failures"`
	InputTokens             int64               `json:"input_tokens"`
	OutputTokens            int64               `json:"output_tokens"`
	TotalTokens             int64               `json:"total_tokens"`
	CacheReadTokens         int64               `json:"cache_read_tokens"`
	CacheWriteTokens        int64               `json:"cache_write_tokens"`
	ToolCalls               int64               `json:"tool_calls"`
	TTFBMillisSum           int64               `json:"ttfb_millis_sum"`
	TTFBSamples             int64               `json:"ttfb_samples"`
	LatencyMillisSum        int64               `json:"latency_millis_sum"`
	CreditsConsumed         float64             `json:"credits_consumed"`
	CreditsUpstream         float64             `json:"credits_upstream"`
	CreditsEstimated        float64             `json:"credits_estimated"`
	CreditUpstreamRequests  int64               `json:"credit_upstream_requests"`
	CreditEstimatedRequests int64               `json:"credit_estimated_requests"`
	CreditUnknownRequests   int64               `json:"credit_unknown_requests"`
	Coverage                *RequestLogCoverage `json:"coverage,omitempty"`
}

type RequestLogCoverage struct {
	EarliestRetainedAt   int64 `json:"earliest_retained_at"`
	LatestRetainedAt     int64 `json:"latest_retained_at"`
	RequestedSince       int64 `json:"requested_since"`
	RequestedUntil       int64 `json:"requested_until"`
	RetentionRows        int   `json:"retention_rows"`
	RetentionSeconds     int64 `json:"retention_seconds"`
	StartsBeforeRetained bool  `json:"starts_before_retained"`
}

// CreditMetricsStore persists credit totals alongside aggregate metrics.
type CreditMetricsStore interface {
	AddCredit(consumed float64, source string) error
}

// CompletionStore records one completed request and all of its counters atomically.
// ttfbObserved preserves sub-millisecond observations in the sample count.
type CompletionStore interface {
	RecordCompletion(RequestLog, bool) error
}

// chatStat 单个 chat 请求的日志统计；handler 挂 defer，请求出口后落一行。
type chatStat struct {
	workBuddyTiming       *workBuddyTiming
	execution             *inference.Observation
	converted             bool
	rawTerminal           inference.Outcome
	streamSwitchOK        bool
	accounting            inference.Finalizer
	chargeChecked         func(string, float64, bool) error
	releaseChecked        func() inference.Outcome
	trafficResult         *trafficResult
	trafficAttempt        *traffic.Lease
	trafficProxy          *traffic.Lease
	trafficAttemptStart   time.Time
	trafficProxyStart     time.Time
	trafficCacheKnown     bool
	upstreamAttempts      int
	queueWait             time.Duration
	id                    string
	start                 time.Time
	route                 string
	model                 string
	mode                  string // "stream" | "sync"
	uid                   string // 完整 uid，展示时只取前 8 位
	region                string // cn 或 global
	ttfb                  time.Duration
	toks                  int // <0 表示 usage 缺失 → 显示 "-"
	inputTokens           int
	totalTokens           int
	cacheRead             int
	cacheWrite            int
	toolCalls             int
	requestedOutputTokens int
	creditsConsumed       float64
	creditSource          string
	passthrough           bool
	errorCode             string
	errorMessage          string
	status                int
	creditPolicy          CreditPolicy
	metricsStore          MetricsStore
	requestLogStore       RequestLogStore
	completionStore       CompletionStore
	// spendHook 影子扣减回调（handler 注入 Pool.SpendCredits）：请求成功
	// 且费用已知（upstream/estimated）时按实际金额扣减，供选号均衡。
	// nil = 不扣（单测未注入 Pool 的场景）。
	spendHook          func(uid string, amount float64)
	chargeHook         func(string, float64, bool)
	releaseChargeLease func()
	chargePossible     bool

	logged bool
}

func (s *chatStat) bindExecution(r *http.Request) {
	s.execution = inference.FromContext(r.Context())
	s.converted, _ = r.Context().Value(convertedChatKey{}).(bool)
}

// MetricsStore receives one aggregate delta when a request finishes.
type MetricsStore interface {
	AddMetrics(requests, successes, failures, inputTokens, outputTokens, totalTokens, cacheRead, cacheWrite, toolCalls, ttfbMillis, ttfbSamples, latencyMillis, lastRequestUnix int64) error
	SnapshotMetrics() map[string]any
}

func newChatStatWithOptions(now time.Time, doc map[string]any, stream bool, metricsStore MetricsStore, requestLogStore RequestLogStore, creditPolicy CreditPolicy, passthrough bool, route string) *chatStat {
	mode := "sync"
	if stream {
		mode = "stream"
	}
	model, requestedOutputTokens := parseRequestMetadataDoc(doc)
	return &chatStat{
		id:                    fmt.Sprintf("req_%d_%d", now.UnixNano(), requestIDSeq.Add(1)),
		start:                 now,
		route:                 route,
		model:                 model,
		mode:                  mode,
		toks:                  -1,
		requestedOutputTokens: requestedOutputTokens,
		passthrough:           passthrough,
		creditPolicy:          creditPolicy,
		metricsStore:          metricsStore,
		requestLogStore:       requestLogStore,
	}
}

// parseRequestMetadata decodes the request body once for the two fields used
// by request logging, avoiding two JSON unmarshals on every request.
func parseRequestMetadata(body []byte) (string, int) {
	var obj struct {
		Model               string `json:"model"`
		MaxCompletionTokens int    `json:"max_completion_tokens"`
		MaxOutputTokens     int    `json:"max_output_tokens"`
		MaxTokens           int    `json:"max_tokens"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return "-", 0
	}
	model := obj.Model
	if model == "" {
		model = "-"
	}
	return model, maxInts(obj.MaxCompletionTokens, obj.MaxOutputTokens, obj.MaxTokens)
}

// parseRequestMetadataDoc 是 parseRequestMetadata 的免解码入口：直接从请求
// 入口已解码好的 body map 读 model 与 max_tokens 字段（typed struct 解码
// 在这里已无必要——map 就在手边）。字段优先级与 parseRequestMetadata 一致。
func parseRequestMetadataDoc(obj map[string]any) (string, int) {
	model, _ := obj["model"].(string)
	if model == "" {
		model = "-"
	}
	tokens := 0
	for _, key := range []string{"max_completion_tokens", "max_output_tokens", "max_tokens"} {
		if v, ok := obj[key].(float64); ok {
			tokens = maxInts(tokens, int(v))
		}
	}
	return model, tokens
}

// done 幂等落一行表格日志。
func (s *chatStat) done() {
	if s.logged {
		return
	}
	s.logged = true
	elapsed := time.Since(s.start)
	status := s.status
	if status == 0 {
		status = 500
	}
	success := status >= 200 && status < 300
	outputTokens := maxInt(s.toks, 0)
	if s.creditSource == "" && !success && s.chargePossible {
		s.creditSource = "unknown"
	}
	if s.creditSource == "" {
		if estimated, ok := s.creditPolicy.Estimate(s.inputTokens, outputTokens, s.cacheRead); ok {
			s.creditsConsumed = estimated
			s.creditSource = "estimated"
		} else {
			s.creditSource = "unknown"
		}
	}
	// Finalize the original WorkBuddy reservation before any traffic/log I/O.
	s.finishAccounting(success)
	if s.mode == "stream" && !s.converted {
		switch {
		case !success:
			s.execution.RecordOutput(inference.Failed)
		case s.passthrough:
			s.execution.RecordOutput(s.rawTerminal)
		default:
			// The normalizer only returns success after its final sentinel.
			s.execution.RecordOutput(inference.Confirmed)
		}
	}
	s.finishTraffic(status, elapsed)
	requestMetrics.requests.Add(1)
	if success {
		requestMetrics.successes.Add(1)
	} else {
		requestMetrics.failures.Add(1)
	}
	requestMetrics.inputTokens.Add(int64(s.inputTokens))
	requestMetrics.outputTokens.Add(int64(outputTokens))
	requestMetrics.totalTokens.Add(int64(s.totalTokens))
	requestMetrics.cacheRead.Add(int64(s.cacheRead))
	requestMetrics.cacheWrite.Add(int64(s.cacheWrite))
	requestMetrics.toolCalls.Add(int64(s.toolCalls))
	requestMetrics.latencyMillis.Add(elapsed.Milliseconds())
	if s.ttfb > 0 {
		requestMetrics.ttfbMillis.Add(s.ttfb.Milliseconds())
		requestMetrics.ttfbSamples.Add(1)
	}
	requestMetrics.lastRequestUnix.Store(time.Now().Unix())
	if s.completionStore == nil && s.metricsStore != nil {
		_ = s.metricsStore.AddMetrics(1, boolInt(success), boolInt(!success), int64(s.inputTokens), int64(outputTokens), int64(s.totalTokens), int64(s.cacheRead), int64(s.cacheWrite), int64(s.toolCalls), s.ttfb.Milliseconds(), boolInt(s.ttfb > 0), elapsed.Milliseconds(), time.Now().Unix())
		if creditStore, ok := s.metricsStore.(CreditMetricsStore); ok && s.creditSource != "unknown" && !strings.HasPrefix(s.model, "raccoon/") {
			_ = creditStore.AddCredit(s.creditsConsumed, s.creditSource)
		}
	}
	if s.completionStore != nil || s.requestLogStore != nil {
		record := RequestLog{
			UpstreamAttempts:      s.upstreamAttempts,
			QueueWaitMillis:       s.queueWait.Milliseconds(),
			ID:                    s.id,
			CreatedAt:             s.start.Unix(),
			Route:                 defaultString(s.route, "/v1/chat/completions"),
			Model:                 s.model,
			Mode:                  s.mode,
			Status:                status,
			AccountUID:            s.uid,
			AccountRegion:         s.region,
			RequestedOutputTokens: int64(s.requestedOutputTokens),
			InputTokens:           int64(s.inputTokens),
			OutputTokens:          int64(outputTokens),
			TotalTokens:           int64(s.totalTokens),
			CacheReadTokens:       int64(s.cacheRead),
			CacheWriteTokens:      int64(s.cacheWrite),
			ToolCalls:             int64(s.toolCalls),
			TTFBMillis:            s.ttfb.Milliseconds(),
			LatencyMillis:         elapsed.Milliseconds(),
			CreditsConsumed:       s.creditsConsumed,
			CreditSource:          s.creditSource,
			Passthrough:           s.passthrough,
			ErrorCode:             s.errorCode,
			ErrorMessage:          s.errorMessage,
		}
		record = record.WithProviderMetadata()
		var err error
		if s.completionStore != nil {
			err = s.completionStore.RecordCompletion(record, s.ttfb > 0)
		} else {
			err = s.requestLogStore.RecordRequest(record)
		}
		if err != nil {
			log.Printf("request persistence failed: %v", err)
		}
	}
	logChatRow(s.ttfb, elapsed, s.model, s.mode, s.uid, status, s.toks, creditLog{value: s.creditsConsumed, source: s.creditSource, errorCode: s.errorCode})
}

func boolInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func maxInt(v, floor int) int {
	if v < floor {
		return floor
	}
	return v
}

func maxInts(values ...int) int {
	max := 0
	for _, value := range values {
		if value > max {
			max = value
		}
	}
	return max
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func (p CreditPolicy) Estimate(inputTokens, outputTokens, cacheRead int) (float64, bool) {
	if p.InputPer1K <= 0 && p.OutputPer1K <= 0 && p.CachedInputPer1K <= 0 {
		return 0, false
	}
	if inputTokens <= 0 && outputTokens <= 0 {
		return 0, false
	}
	normalInput := maxInt(inputTokens-cacheRead, 0)
	credits := float64(normalInput)/1000*p.InputPer1K +
		float64(cacheRead)/1000*p.CachedInputPer1K +
		float64(outputTokens)/1000*p.OutputPer1K
	return credits, credits >= 0
}

func metricsSnapshot() map[string]any {
	requests := requestMetrics.requests.Load()
	ttfbSamples := requestMetrics.ttfbSamples.Load()
	avgLatencyMS := int64(0)
	if requests > 0 {
		avgLatencyMS = requestMetrics.latencyMillis.Load() / requests
	}
	avgTTFBMS := int64(0)
	if ttfbSamples > 0 {
		avgTTFBMS = requestMetrics.ttfbMillis.Load() / ttfbSamples
	}
	return map[string]any{
		"requests": requests, "successes": requestMetrics.successes.Load(), "failures": requestMetrics.failures.Load(),
		"input_tokens": requestMetrics.inputTokens.Load(), "output_tokens": requestMetrics.outputTokens.Load(), "total_tokens": requestMetrics.totalTokens.Load(),
		"cache_read_tokens": requestMetrics.cacheRead.Load(), "cache_write_tokens": requestMetrics.cacheWrite.Load(), "tool_calls": requestMetrics.toolCalls.Load(),
		"avg_ttfb_ms": avgTTFBMS, "avg_latency_ms": avgLatencyMS, "last_request_at": requestMetrics.lastRequestUnix.Load(),
	}
}

// chatStatsReader 在流式透传时抓取 SSE 末帧的 usage.completion_tokens 精确值，
// 并记录首个 data 帧的 TTFB；原始字节原样返回给下游透传。
// 注意：不做 rune 估算，token 数一律采信上游 usage。
type chatStatsReader struct {
	cacheKnown     bool
	r              io.Reader
	start          time.Time
	ttfb           time.Duration
	seen           bool // 已见过首个 data 帧（TTFB 只记一次）
	finished       bool // logical terminal reached; buffered bytes must not change usage
	sawSentinel    bool
	sawChoice      bool
	unparsedFrame  bool
	hasOutputUsage bool
	hasUsage       bool // 末帧是否带 usage
	tokens         int
	inputTokens    int
	totalTokens    int
	cacheRead      int
	cacheWrite     int
	toolCalls      int
	credits        float64
	hasCredits     bool
	responseID     string
	toolCallIDs    map[string]struct{}
	line           []byte // bounded observation only; never delays forwarding bytes
	overlong       bool
}

// Match the normalized SSE frame limit; raw passthrough still preserves larger
// lines, but the optional statistics parser does not retain or decode them.
const maxChatStatsLineBytes = 1 << 20

// newChatStatsReaderSince 以 since 为 TTFB 计时起点（通常是请求进入 handler 的时刻）。
func newChatStatsReaderSince(r io.Reader, since time.Time) *chatStatsReader {
	return &chatStatsReader{r: r, start: since, toolCallIDs: make(map[string]struct{})}
}

// TTFB 返回首个 data 帧到达耗时；无帧时为 0。
func (s *chatStatsReader) TTFB() time.Duration { return s.ttfb }

// Tokens 返回末帧 usage.completion_tokens 与是否缺失；无 usage 时 ok=false。
func (s *chatStatsReader) Tokens() (int, bool) { return s.tokens, s.hasUsage }
func (s *chatStatsReader) UsageStats() (input, output, total, cacheRead, cacheWrite, toolCalls int) {
	return s.inputTokens, s.tokens, s.totalTokens, s.cacheRead, s.cacheWrite, s.toolCalls
}
func (s *chatStatsReader) CreditUsage() (float64, bool) { return s.credits, s.hasCredits }
func (s *chatStatsReader) ResponseID() string           { return s.responseID }

// parseSSELine 解析一行 "data: {...}"：首帧记 TTFB，含 usage 时采信精确 completion_tokens。
func (s *chatStatsReader) parseSSELine(line string) {
	if s.finished {
		return
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "data:") {
		return
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "[DONE]" {
		s.finished, s.sawSentinel = true, true
		return
	}
	if !s.seen {
		s.seen = true
		s.ttfb = time.Since(s.start)
		if s.ttfb == 0 {
			// Preserve the fact that a data frame was observed even when the
			// reader and clock sample fall in the same tick.
			s.ttfb = time.Nanosecond
		}
	}
	// Decode each SSE payload once with a typed struct. The map-based decode
	// allocated hundreds of interface boxes per frame for token-heavy streams;
	// the struct decode keeps the same field precedence without any boxing.
	// usage 的别名很多（prompt/input、completion/output、各家 cache 命名），
	// 全部列入同一个 struct，缺字段解码为零值，语义与旧 map 版一致
	// （各口径仍取 max）。json.RawMessage 不需要的字段直接不解码。
	var chunk sseStatsChunk
	if json.Unmarshal([]byte(payload), &chunk) != nil {
		// A malformed stats field can mask an upstream error in raw mode.
		s.unparsedFrame = true
		return
	}
	// A single underlying Read may contain frames beyond the terminal event.
	// Observe any usage attached to the error itself, but never later frames.
	// finish_reason is not terminal here: providers may send usage after it.
	s.finished = (len(chunk.Error) > 0 && string(chunk.Error) != "null") || upstream.BusinessCode([]byte(payload)) != 0
	if s.responseID == "" {
		s.responseID = upstream.ResponseIDFromStats(
			chunk.RequestID, chunk.RequestIDCamel, chunk.RequestIDUpper,
			chunk.RecordID, chunk.RecordIDCamel, chunk.RecordIDUpper,
			chunk.ID)
	}
	if credits, ok := chunk.creditUsage(); ok {
		s.credits = credits
		s.hasCredits = true
	}
	if len(chunk.Choices) > 0 {
		s.sawChoice = true
		if s.toolCallIDs == nil {
			s.toolCallIDs = make(map[string]struct{})
		}
		for _, choice := range chunk.Choices {
			for _, call := range choice.Delta.ToolCalls {
				key := fmt.Sprintf("index:%d", call.Index)
				if _, seen := s.toolCallIDs[key]; !seen {
					s.toolCallIDs[key] = struct{}{}
					s.toolCalls++
				}
			}
		}
	}
	usage := chunk.Usage
	if usage.empty() {
		return
	}
	if usage.hasInput || usage.hasOutput || usage.hasTotal {
		s.hasUsage = true
	}
	if usage.hasOutput {
		s.hasOutputUsage = true
		s.tokens = maxInts(usage.CompletionTokens, usage.OutputTokens)
	}
	if usage.hasInput {
		s.inputTokens = maxInts(usage.PromptTokens, usage.InputTokens)
	}
	if usage.hasTotal {
		s.totalTokens = usage.TotalTokens
	} else if usage.hasInput || usage.hasOutput {
		s.totalTokens = s.inputTokens + s.tokens
	}
	if usage.hasRead {
		s.cacheKnown = true
		s.cacheRead = maxInts(usage.PromptCacheHitTokens, usage.CacheReadInputTokens, usage.PromptTokensDetails.CachedTokens, usage.InputTokensDetails.CachedTokens)
	}
	if usage.hasWrite {
		s.cacheWrite = maxInts(usage.PromptCacheMissTokens, usage.CacheCreationInputTokens, usage.InputTokensDetails.CacheCreationInputTokens, usage.InputTokensDetails.CacheWriteTokens)
	}

}

// sseStatsChunk 是统计层对单帧 SSE payload 的 typed 解码目标。只列统计
// 需要的字段；未知字段忽略（与旧 map 版一致——旧版只按已知键取值）。
// ID 字段的驼峰变体（requestId/requestID/recordId/recordID）与 snake_case
// 并存，全部列入以保持与 map 版 ResponseID 相同的命中率。
type sseStatsChunk struct {
	RequestID      string          `json:"request_id"`
	RequestIDCamel string          `json:"requestId"`
	RequestIDUpper string          `json:"requestID"`
	RecordID       string          `json:"record_id"`
	RecordIDCamel  string          `json:"recordId"`
	RecordIDUpper  string          `json:"recordID"`
	ID             string          `json:"id"`
	Error          json.RawMessage `json:"error"`
	Choices        []struct {
		Delta struct {
			ToolCalls []struct {
				Index int `json:"index"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage sseStatsUsage `json:"usage"`
}

// sseStatsUsage 覆盖上游/兼容层用过的全部 token 计数字段命名。
// nested details 与平级字段并存时取 max（对齐旧 map 实现的 maxInts 口径）。
type sseStatsUsage struct {
	hasInput, hasOutput, hasTotal, hasRead, hasWrite bool
	PromptTokens                                     int `json:"prompt_tokens"`
	InputTokens                                      int `json:"input_tokens"`
	CompletionTokens                                 int `json:"completion_tokens"`
	OutputTokens                                     int `json:"output_tokens"`
	TotalTokens                                      int `json:"total_tokens"`

	PromptCacheHitTokens     int `json:"prompt_cache_hit_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	PromptCacheMissTokens    int `json:"prompt_cache_miss_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`

	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails struct {
		CachedTokens             int `json:"cached_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheWriteTokens         int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`

	// credit 裸名优先（WorkBuddy 真实字段），长名兜底（兼容层/参考实现）。
	// 用 *float64 而非裸 float64：credit=0 是合法观测（费用舍入到 0），
	// 必须与"字段缺失"（nil）区分，语义对齐 map 版 extractCreditUsage 的
	// 键序契约（见 credit_field_test.go）。
	Credit           *float64 `json:"credit"`
	CreditsConsumed  *float64 `json:"credits_consumed"`
	CreditConsumed   *float64 `json:"credit_consumed"`
	CreditsUsed      *float64 `json:"credits_used"`
	CreditUsed       *float64 `json:"credit_used"`
	UsedCredits      *float64 `json:"used_credits"`
	ConsumedCredits  *float64 `json:"consumed_credits"`
	CostCredits      *float64 `json:"cost_credits"`
	BillableCredits  *float64 `json:"billable_credits"`
	CreditCost       *float64 `json:"credit_cost"`
	CreditsConsumedC *float64 `json:"creditsConsumed"`
	CreditConsumedC  *float64 `json:"creditConsumed"`
	CreditsUsedC     *float64 `json:"creditsUsed"`
	CreditUsedC      *float64 `json:"creditUsed"`
	UsedCreditsC     *float64 `json:"usedCredits"`
	ConsumedCreditsC *float64 `json:"consumedCredits"`
	CostCreditsC     *float64 `json:"costCredits"`
	BillableCreditsC *float64 `json:"billableCredits"`
	CreditCostC      *float64 `json:"creditCost"`
}

// Presence is separate from numeric value: zero is a valid cache observation.
func (u *sseStatsUsage) UnmarshalJSON(data []byte) error {
	type plain sseStatsUsage
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*u = sseStatsUsage(value)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	has := func(keys ...string) bool {
		for _, k := range keys {
			if v := raw[k]; len(v) > 0 && string(v) != "null" {
				return true
			}
		}
		return false
	}
	nested := func(key string, keys ...string) bool {
		var details map[string]json.RawMessage
		if json.Unmarshal(raw[key], &details) != nil {
			return false
		}
		for _, k := range keys {
			if v := details[k]; len(v) > 0 && string(v) != "null" {
				return true
			}
		}
		return false
	}
	u.hasInput = has("prompt_tokens", "input_tokens")
	u.hasOutput = has("completion_tokens", "output_tokens")
	u.hasTotal = has("total_tokens")
	u.hasRead = has("prompt_cache_hit_tokens", "cache_read_input_tokens") || nested("prompt_tokens_details", "cached_tokens") || nested("input_tokens_details", "cached_tokens")
	u.hasWrite = has("prompt_cache_miss_tokens", "cache_creation_input_tokens") || nested("input_tokens_details", "cache_creation_input_tokens", "cache_write_tokens")
	return nil
}

func (s *chatStatsReader) CacheUsageKnown() bool { return s.cacheKnown }

func cacheUsagePresent(resp map[string]any) bool {
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return false
	}
	for _, k := range []string{"prompt_cache_hit_tokens", "cache_read_input_tokens"} {
		if _, ok := usageInt(u[k]); ok {
			return true
		}
	}
	for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d, ok := u[k].(map[string]any); ok {
			if _, ok := usageInt(d["cached_tokens"]); ok {
				return true
			}
		}
	}
	return false
}

func (u sseStatsUsage) empty() bool {
	return u == sseStatsUsage{}
}

// creditUsage 提取本帧携带的真实费用，键序与 map 版 extractCreditUsage 的
// 契约一致：裸名 "credit" 最优先，其后长名（snake/camel 同序）；nil（字段
// 缺失）与负值/非法值一律跳过继续向后。credit=0 合法（ok=true）。
func (c sseStatsChunk) creditUsage() (float64, bool) {
	u := c.Usage
	for _, p := range []*float64{
		u.Credit,
		u.CreditsConsumed, u.CreditConsumed, u.CreditsUsed, u.CreditUsed,
		u.UsedCredits, u.ConsumedCredits, u.CostCredits, u.BillableCredits, u.CreditCost,
		u.CreditsConsumedC, u.CreditConsumedC, u.CreditsUsedC, u.CreditUsedC,
		u.UsedCreditsC, u.ConsumedCreditsC, u.CostCreditsC, u.BillableCreditsC, u.CreditCostC,
	} {
		if p != nil && validCreditValue(*p) {
			return *p, true
		}
	}
	return 0, false
}

// Read 返回原始数据，同时解析统计 TTFB/token。
func (s *chatStatsReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	for _, b := range p[:n] {
		if b == '\n' {
			if !s.overlong {
				s.parseSSELine(string(s.line))
			}
			s.line, s.overlong = s.line[:0], false
		} else if !s.overlong {
			if len(s.line) < maxChatStatsLineBytes {
				s.line = append(s.line, b)
			} else {
				s.line, s.overlong = nil, true
				if !s.finished {
					s.unparsedFrame = true
				}
			}
		}
	}
	if err != nil {
		if len(s.line) > 0 && !s.overlong {
			s.parseSSELine(string(s.line))
		}
		s.line, s.overlong = s.line[:0], false
	}
	return n, err
}

// parseModelFromBody 从请求 JSON 取 model 字段，缺省标 "-"。
func parseModelFromBody(body []byte) string {
	var obj struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &obj); err != nil || obj.Model == "" {
		return "-"
	}
	return obj.Model
}

func parseRequestedOutputTokens(body []byte) int {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return 0
	}
	for _, key := range []string{"max_completion_tokens", "max_output_tokens", "max_tokens"} {
		if value, ok := usageInt(obj[key]); ok && value > 0 {
			return value
		}
	}
	return 0
}

// completionTokens 从 Aggregate 返回的响应中提取 usage.completion_tokens；缺失返回 -1。
func completionTokens(resp map[string]any) int {
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return -1
	}
	for _, key := range []string{"completion_tokens", "output_tokens"} {
		if value, ok := usageInt(u[key]); ok {
			return value
		}
	}
	return -1
}

func usageStats(resp map[string]any, s *chatStat) {
	if credits, ok := extractCreditUsage(resp); ok {
		s.creditsConsumed = credits
		s.creditSource = "upstream"
	}
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return
	}
	for _, key := range []string{"prompt_tokens", "input_tokens"} {
		if value, ok := usageInt(u[key]); ok {
			s.inputTokens = maxInts(s.inputTokens, value)
		}
	}
	for _, key := range []string{"completion_tokens", "output_tokens"} {
		if value, ok := usageInt(u[key]); ok {
			s.toks = maxInts(maxInt(s.toks, 0), value)
		}
	}
	if value, ok := usageInt(u["total_tokens"]); ok {
		s.totalTokens = value
	}
	if s.totalTokens == 0 && (s.inputTokens > 0 || s.toks > 0) {
		s.totalTokens = s.inputTokens + maxInt(s.toks, 0)
	}
	cacheRead := 0
	for _, key := range []string{"prompt_cache_hit_tokens", "cache_read_input_tokens"} {
		if v, ok := usageInt(u[key]); ok {
			cacheRead = maxInts(cacheRead, v)
		}
	}
	cacheWrite := 0
	for _, key := range []string{"prompt_cache_miss_tokens", "cache_creation_input_tokens"} {
		if v, ok := usageInt(u[key]); ok {
			cacheWrite = maxInts(cacheWrite, v)
		}
	}
	// Responses API and several OpenAI-compatible providers expose cache usage
	// in nested *_tokens_details objects rather than flat fields.
	for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if details, ok := u[key].(map[string]any); ok {
			if v, ok := usageInt(details["cached_tokens"]); ok {
				cacheRead = maxInts(cacheRead, v)
			}
		}
	}
	if details, ok := u["input_tokens_details"].(map[string]any); ok {
		for _, key := range []string{"cache_creation_input_tokens", "cache_write_tokens"} {
			if v, ok := usageInt(details[key]); ok {
				cacheWrite = maxInts(cacheWrite, v)
			}
		}
	}
	s.cacheRead = cacheRead
	s.cacheWrite = cacheWrite
	if choices, ok := resp["choices"].([]any); ok && len(choices) > 0 {
		if c, ok := choices[0].(map[string]any); ok {
			if m, ok := c["message"].(map[string]any); ok {
				if calls, ok := m["tool_calls"].([]any); ok {
					s.toolCalls = len(calls)
				}
			}
		}
	}
}

func extractCreditUsage(resp map[string]any) (float64, bool) {
	if resp == nil {
		return 0, false
	}
	// 首位是裸名 "credit"：这是 WorkBuddy 上游**实际**使用的字段
	// （usage.credit，值已四舍五入到 0.01，流式末帧与非流式都有）。
	// 它必须排在长名之前，否则长名分支一旦命中就会盖掉真实费用；
	// 曾经因为整张表都没有裸名，导致所有请求记为 unknown / 0。
	creditKeys := []string{
		"credit",
		"credits_consumed", "credit_consumed", "credits_used", "credit_used", "used_credits", "consumed_credits", "cost_credits", "billable_credits", "credit_cost",
		"creditsConsumed", "creditConsumed", "creditsUsed", "creditUsed", "usedCredits", "consumedCredits", "costCredits", "billableCredits", "creditCost",
	}
	for _, key := range creditKeys {
		if value, ok := numberFloat(resp[key]); ok && validCreditValue(value) {
			return value, true
		}
	}
	for _, containerKey := range []string{"usage", "billing", "bill", "meter", "metrics", "meta", "metadata"} {
		container, ok := resp[containerKey].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range creditKeys {
			if value, ok := numberFloat(container[key]); ok && validCreditValue(value) {
				return value, true
			}
		}
	}
	return 0, false
}

func validCreditValue(value float64) bool {
	return value >= 0 && !math.IsInf(value, 0) && !math.IsNaN(value)
}

func usageInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case float32:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

func numberFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		value, err := n.Float64()
		return value, err == nil
	case string:
		value, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return value, err == nil
	default:
		return 0, false
	}
}

// uidPrefix 只显示 uid 前 8 位；空 uid 显示 "-"。
func uidPrefix(uid string) string {
	if uid == "" {
		return "-"
	}
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

// sanitizeLogCell 把客户端可控的字符串净化成安全的日志单元格。
//
// 两个真实问题：
//  1. 旧的 model[:11] 是**按字节**截断。model 直接来自请求体的 "model"
//     字段，没有任何白名单校验，所以一个含多字节字符的名字会被切成非法
//     UTF-8（实测 "模模模\xe6\xa8"），既污染日志又让后续解析/检索出错。
//     这里改成按 rune 截断。
//  2. 控制字符（\r、\n、ESC、其它 C0/C1）原样进日志。\r 能把光标拉回行首
//     再覆盖整行，ESC 序列能操纵终端、伪造出"看起来正常"的日志行，从而
//     掩盖真实攻击痕迹。日志是审计证据，必须净化。
func sanitizeLogCell(s string, maxRunes int) string {
	if s == "" {
		return s
	}
	// 先把非法 UTF-8 换成替换字符，避免截断产出坏字节。
	s = strings.ToValidUTF8(s, "?")
	var b strings.Builder
	b.Grow(len(s))
	count := 0
	for _, r := range s {
		// 控制字符（含 DEL）一律丢弃；保留普通可见字符与空格。
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		if maxRunes > 0 && count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// logChatRow 打印一行请求级表格日志（直接输出 stdout，无 log 时间戳前缀）。
// toks<0 表示 usage 缺失，显示 "-"。
type creditLog struct {
	value     float64
	source    string
	errorCode string
}

func logChatRow(ttfb, total time.Duration, model, mode, uid string, status int, toks int, credits ...creditLog) {
	if !chatLogEnabled {
		return
	}
	seq := chatSeq.Add(1)
	// model 来自请求体、未被白名单校验；mode/uid/errorCode 也一并净化，
	// 因为它们都会进入同一条表格日志。按 rune 截断 + 去掉控制字符，
	// 细节见 sanitizeLogCell。
	model = sanitizeLogCell(model, 11)
	mode = sanitizeLogCell(mode, 16)
	uid = sanitizeLogCell(uid, 64)
	tokField := "-"
	tokpsField := "-"
	if toks >= 0 {
		tokField = fmt.Sprintf("%d", toks)
		if total > 0 {
			tokpsField = fmt.Sprintf("%.1f", float64(toks)/total.Seconds())
		} else {
			tokpsField = "0.0"
		}
	}
	ttfbMS := "-"
	if ttfb > 0 {
		ttfbMS = fmt.Sprintf("%dms", ttfb.Milliseconds())
	}
	creditField := ""
	if len(credits) > 0 && credits[0].source != "" && credits[0].source != "unknown" {
		creditField = fmt.Sprintf(" | credits=%.4g(%s)", credits[0].value, credits[0].source)
	}
	if len(credits) > 0 && credits[0].errorCode != "" {
		creditField += " | error=" + sanitizeLogCell(credits[0].errorCode, 64)
	}
	fmt.Fprintf(os.Stdout, "| #%03d | %s | %s | %s | %d | uid=%s | TTFB=%s | tok=%s | %stok/s | total=%.1fs%s |\n",
		seq,
		time.Now().Format("15:04:05"),
		model,
		mode,
		status,
		uidPrefix(uid),
		ttfbMS,
		tokField,
		tokpsField,
		total.Seconds(),
		creditField,
	)
}

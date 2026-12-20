package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
	"workbuddy2api/internal/upstream"
)

func (h *Handler) codeArtsChat(w http.ResponseWriter, r *http.Request, original []byte, doc map[string]any, model provider.Model) {
	stream, _ := doc["stream"].(bool)
	// Vendor pricing is deliberately unknown until a CodeArts-specific policy
	// is configured. No Tencent rate estimate or shadow balance is applied.
	st := newChatStatWithOptions(time.Now(), doc, stream, h.cfg.MetricsStore, h.cfg.RequestLogStore, CreditPolicy{}, false, r.URL.Path)
	st.bindExecution(r)
	st.completionStore = h.cfg.CompletionStore
	st.creditSource = "unknown"
	st.trafficResult, _ = r.Context().Value(trafficResultKey{}).(*trafficResult)
	defer st.done()
	defer captureChatStat(r.Context(), st)
	defer finishPlaygroundStat(r, st)
	fail := func(err error) {
		status, code, message := codeArtsFailure(err)
		st.status = status
		setRequestError(st, code, message)
		if !st.execution.OutputStarted() {
			writeOpenAIError(w, status, code, message)
		}
	}
	if h.cfg.CodeArts == nil {
		fail(codeartsruntime.ErrUnavailable)
		return
	}
	resolved, err := h.resolveSession(doc, r)
	if err != nil {
		st.status = 400
		setRequestError(st, "invalid_request", "invalid conversation identity")
		writeOpenAIError(w, 400, "invalid_request", "invalid conversation identity")
		return
	}
	r = withRequestSession(r, resolved)
	prepared, err := h.prepareProviderRequest(provider.CodeArts, doc, r, resolved)
	if err != nil {
		fail(err)
		return
	}
	outbound := prepared.Document
	captureNormalized(r.Context(), prepared.Body)
	policy := upstream.StreamPolicy{Idle: 120 * time.Second}
	if h.cfg.Upstream != nil {
		policy = h.cfg.Upstream.RequestPolicy(stream)
	}
	// CodeArts owns its shared admission/authentication budget of two sends.
	// One outer attempt prevents the executor from stacking another budget.
	execution := inference.NewRequest(r.Context(), 1, st.execution, policy.Total)
	defer execution.Close()
	requestCtx := execution.Context()
	attempt, err := execution.Begin()
	if err != nil {
		fail(err)
		return
	}
	queueStarted := time.Now()
	currentAllow := func() (map[string]bool, error) { return h.codeArtsCurrentAllow(r) }
	lease, err := h.cfg.CodeArts.AcquireLease(requestCtx, model.Native, currentAllow, resolved.Identity.AccountKey(model.Public))
	st.queueWait = time.Since(queueStarted)
	if err != nil {
		st.execution.RecordAdmissionError(err)
		fail(err)
		return
	}
	defer attempt.Finish(func() (inference.Outcome, inference.Outcome) {
		// Release waits for heartbeat cleanup and repeats the same receipt even
		// when EOF or Close already released the runtime's original handle.
		release := inference.Confirmed
		if lease.Release(context.Background()) != nil {
			release = inference.Unknown
		}
		// There is no local CodeArts ledger. The amount remains unknown
		// in the request log, independently of the release receipt.
		return inference.NotApplicable, release
	})
	st.uid, st.region = lease.Account.ID, "cn"
	attemptCtx := h.codeArtsTrafficContext(requestCtx, st, lease.Account.ID, lease.Account.Label)
	admission := func() error {
		allow, err := currentAllow()
		if err != nil {
			return err
		}
		if allow != nil && !allow[lease.Account.ID] {
			return codeartsruntime.ErrUnavailable
		}
		return nil
	}
	var rc io.ReadCloser
	err = attempt.Dispatch(admission, func() error {
		var sendErr error
		rc, sendErr = lease.ChatStreamWithAdmission(attemptCtx, outbound, st.id, func() error {
			return attempt.CheckAuthorization(admission)
		})
		return sendErr
	})
	st.upstreamAttempts = lease.AttemptCount()
	if err != nil {
		fail(err)
		return
	}
	attempt.Complete(accountpolicy.Started, false)
	rc = upstream.WrapStreamBody(rc, 0, policy.Idle, execution.Close)
	defer rc.Close()
	// The shared response converters consume the standard OpenAI SSE shape.
	// Only public model names are rewritten, without touching signed requests.
	reader := &codeArtsPublicReader{ReadCloser: rc, reader: bufio.NewReaderSize(rc, 32<<10), model: model.Public, onFailure: func(failure error) {
		_ = lease.ReportFailure(attemptCtx, failure)
	}}
	stats := newChatStatsReaderSince(reader, st.start)
	stats.liveTraffic = h.cfg.Traffic
	output := upstream.NewChatOutput(doc, "")
	if stream {
		st.status = 200
		err = output.Stream(w, stats, false)
	} else {
		var response map[string]any
		response, err = output.Aggregate(stats)
		if err == nil {
			st.status = 200
			response["model"] = model.Public
			writeChatAggregate(w, response)
		}
	}
	st.ttfb = stats.TTFB()
	st.inputTokens, st.toks, st.totalTokens, st.cacheRead, st.cacheWrite, st.toolCalls = stats.UsageStats()
	st.trafficCacheKnown = stats.CacheUsageKnown()
	if _, ok := stats.Tokens(); !ok {
		st.toks = -1
	}
	if id := stats.ResponseID(); id != "" {
		st.id = id
	}
	if err != nil {
		st.status = 502
		setRequestError(st, "codearts_stream_error", "CodeArts stream ended without a complete response")
		if !stream {
			writeOpenAIError(w, 502, "codearts_stream_error", "CodeArts stream ended without a complete response")
		}
		return
	}
	st.status = 200
}

// A bounded event reader preserves native tool/reasoning/usage events. There is
// no goroutine or retry after output, and Close always reaches the lease.
type codeArtsPublicReader struct {
	io.ReadCloser
	reader    *bufio.Reader
	pending   []byte
	model     string
	terminal  error
	onFailure func(error)
}

func (r *codeArtsPublicReader) Read(p []byte) (int, error) {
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
	for {
		var data [][]byte
		total := 0
		for {
			var line []byte
			for {
				part, err := r.reader.ReadSlice('\n')
				total += len(part)
				if total > 1<<20 {
					r.terminal = errors.New("CodeArts stream frame too large")
					return 0, r.terminal
				}
				line = append(line, part...)
				if err == bufio.ErrBufferFull {
					continue
				}
				if err != nil {
					r.terminal = err
				}
				break
			}
			line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			if bytes.HasPrefix(line, []byte("data:")) {
				data = append(data, bytes.TrimPrefix(line[5:], []byte(" ")))
			}
			if len(line) == 0 || r.terminal != nil {
				break
			}
		}
		if len(data) == 0 {
			if r.terminal != nil {
				return 0, r.terminal
			}
			continue
		}
		payload := bytes.TrimSpace(bytes.Join(data, []byte("\n")))
		var line []byte
		if bytes.Equal(payload, []byte("[DONE]")) {
			line = []byte("data: [DONE]\n\n")
		} else {
			var obj map[string]any
			if json.Unmarshal(payload, &obj) != nil || obj == nil {
				r.terminal = errors.New("CodeArts stream contains an invalid event")
				return 0, r.terminal
			}
			if failure := codearts.ParseStreamError(payload); failure != nil {
				_, code, message := codeArtsFailure(failure)
				obj = map[string]any{"error": map[string]string{"code": code, "message": message, "type": "upstream_error"}}
				if r.onFailure != nil {
					r.onFailure(failure)
				}
				r.terminal = io.EOF
			}
			if _, ok := obj["model"]; ok {
				obj["model"] = r.model
			}
			encoded, err := json.Marshal(obj)
			if err != nil {
				return 0, err
			}
			line = append(append([]byte("data: "), encoded...), '\n', '\n')
		}
		n := copy(p, line)
		r.pending = line[n:]
		return n, nil
	}
}

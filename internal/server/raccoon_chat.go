package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
	"workbuddy2api/internal/traffic"
	"workbuddy2api/internal/upstream"
)

func (h *Handler) accountJobs() *collection.Manager {
	if h.cfg.AccountJobs != nil {
		return h.cfg.AccountJobs
	}
	return h.cfg.Collection
}

// A rejected credential already has a durable RenewRequested marker. If the
// owner cannot accept this optional wakeup, the next scan will reconcile it.
func (h *Handler) scheduleRaccoonRecovery(rt *rr.Runtime, rejected rr.Account) {
	done, admitted := lifecycle.Default.Enter()
	if !admitted {
		return
	}
	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(context.Background(), authRecoveryTimeout)
		defer cancel()
		jobs := h.accountJobs()
		if jobs == nil {
			_ = rt.RecoverUnauthorized(ctx, rejected)
			return
		}
		_ = jobs.RunTask(ctx, collection.TaskRequest{UID: "raccoon/" + rejected.ID, Kind: "authorization", Admitted: true, Run: func(task context.Context) error {
			return rt.RecoverUnauthorizedPaced(task, rejected, jobs.WaitRequest)
		}})
	}()
}

func (h *Handler) raccoonChat(w http.ResponseWriter, r *http.Request, doc map[string]any, ref provider.Model) {
	stream, _ := doc["stream"].(bool)
	st := newChatStatWithOptions(time.Now(), doc, stream, h.cfg.MetricsStore, h.cfg.RequestLogStore, CreditPolicy{}, false, r.URL.Path)
	st.bindExecution(r)
	st.completionStore = h.cfg.CompletionStore
	st.creditSource = "unknown"
	st.trafficResult, _ = r.Context().Value(trafficResultKey{}).(*trafficResult)
	defer st.done()
	defer captureChatStat(r.Context(), st)
	defer finishPlaygroundStat(r, st)
	var failure *rc.Failure
	fail := func(err error) {
		failure = rr.Failure(err)
		st.status = failure.Status
		setRequestError(st, failure.Code, failure.Code)
		if !st.execution.OutputStarted() {
			writeOpenAIError(w, st.status, failure.Code, failure.Code)
		}
	}
	rt := h.cfg.Raccoon
	if rt == nil {
		fail(rc.Fail(503, "raccoon_unavailable"))
		return
	}
	if err := h.normalizeProviderTranscript(provider.Raccoon, doc); err != nil {
		fail(err)
		return
	}
	resolved, err := h.resolveSession(doc, r)
	if err != nil {
		fail(rc.Fail(400, "invalid_session"))
		return
	}
	r = withRequestSession(r, resolved)
	prepared, err := h.prepareProviderRequest(provider.Raccoon, doc, r, resolved)
	if err != nil {
		fail(err)
		return
	}
	doc = prepared.Document
	captureNormalized(r.Context(), prepared.Body)
	policy := upstream.StreamPolicy{Idle: 120 * time.Second}
	if h.cfg.Upstream != nil {
		policy = h.cfg.Upstream.RequestPolicy(stream)
	}
	execution := inference.NewRequest(r.Context(), 3, st.execution, policy.Total)
	defer execution.Close()
	ctx := execution.Context()
	// Both vendors recheck the same authenticated principal and latest grants.
	current := func() (map[string]bool, error) {
		allow, e := h.providerCurrentAllow(r, provider.Raccoon)
		if e != nil {
			return nil, rc.Fail(403, "provider_not_allowed")
		}
		return allow, nil
	}
	key := resolved.Identity.AccountKey(ref.Public)
	route := rr.Route{Router: h.cacheRouter, Tried: map[string]bool{}, Recheck: current}
	route.DisableBinding = resolved.Identity.Source == "prefix" && (h.cacheRouter == nil || h.cacheRouter.Config().Shadow)
	if h.cacheRouter != nil {
		route.Tenant = h.cacheRouter.Hash(routeNamespace(r))
		route.Trace = h.cacheRouter.Build(routeNamespace(r), ref.Public, doc)
		route.Wait = h.cacheRouter.Config().WaitTimeout
	}
	var lease *rr.Lease
	var body io.ReadCloser
	var sent time.Time
	var last error
	var aborted bool
	var executionAttempt *inference.Attempt
	for {
		var beginErr error
		executionAttempt, beginErr = execution.Begin()
		if beginErr != nil {
			fail(beginErr)
			return
		}
		allowed, e := current()
		if e != nil {
			fail(e)
			return
		}
		started := time.Now()
		lease, e = rt.AcquireRoute(ctx, ref.Native, key, allowed, route)
		waited := time.Since(started)
		st.queueWait += waited
		route.Wait -= waited
		if e != nil {
			st.execution.RecordAdmissionError(e)
			if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
				fail(rc.Fail(503, "queue_canceled"))
				return
			}
			if last != nil && rr.Failure(e).Code == "no_healthy_account" {
				e = last
			}
			fail(e)
			return
		}
		a := lease.Account
		attemptLease, currentAttempt := lease, executionAttempt
		var terminalErr error
		// Each acquired lease has one terminal operation. Keep the successful
		// handle separate from the next iteration's variables.
		finish := func(dispatched bool, f *rc.Failure, canceled bool, points float64, known bool) error {
			currentAttempt.Finish(func() (inference.Outcome, inference.Outcome) {
				if dispatched {
					terminalErr = attemptLease.SettleDispatched(f, canceled, points, known)
				} else {
					terminalErr = attemptLease.Finish(f, canceled)
				}
				return raccoonAccounting(dispatched, terminalErr)
			})
			return terminalErr
		}
		// Covers a panic or a newly added early return without repeating the
		// terminal operation already selected below.
		defer func() { _ = finish(currentAttempt.Sends() > 0, nil, true, 0, false) }()
		attempt, stop := context.WithCancel(ctx)
		go lease.Keep(attempt, stop)
		st.uid, st.region = provider.GroupKey(provider.Raccoon, a.ID), "cn"
		if h.cfg.Traffic != nil {
			attempt = h.beginTrafficAttempt(attempt, st, st.uid, a.Label, time.Now())
		}
		client, e := rt.Client(attempt, &a, "chat")
		localFailure := e != nil
		if e == nil {
			allowed, e = current()
			if e != nil || allowed != nil && !allowed[a.ID] {
				stop()
				_ = finish(false, nil, true, 0, false)
				fail(rc.Fail(403, "provider_not_allowed"))
				return
			}
			latest, check := rt.Get(attempt, a.ID)
			if check != nil || latest.Ref != a.Ref || latest.Reason(ref.Native) != "" {
				stop()
				_ = finish(false, nil, true, 0, false)
				fail(rc.Fail(503, "account_unavailable"))
				return
			}
			e = executionAttempt.Dispatch(func() error {
				allowed, err := current()
				if err != nil {
					return err
				}
				if allowed != nil && !allowed[a.ID] {
					return rc.Fail(403, "provider_not_allowed")
				}
				if err := attempt.Err(); err != nil {
					return err
				}
				return nil
			}, func() error {
				st.upstreamAttempts++
				sent = time.Now()
				var err error
				body, err = client.Chat(attempt, doc, ref.Native)
				return err
			})
			localFailure = executionAttempt.Sends() == 0
		}
		if e == nil {
			executionAttempt.Complete(accountpolicy.Started, false)
			defer stop()
			defer func() {
				// Closing a consumed body cancels the transport too. It must not
				// turn an upstream failure into a client cancellation.
				canceled := aborted || (st.status != 200 && r.Context().Err() != nil)
				execution.Close()
				if e := finish(true, failure, canceled, st.creditsConsumed, st.creditSource != "unknown"); e != nil {
					log.Print("[raccoon] could not commit lease settlement")
				}
			}()
			break
		}
		f := rr.Failure(e)
		canceled := attempt.Err() != nil
		stop()
		var finishErr error
		finishErr = finish(!localFailure && f.Code == "raccoon_network_error", f, canceled, 0, false)
		if finishErr == nil && !canceled && f.Renewable401 && a.Renewable {
			h.scheduleRaccoonRecovery(rt, a)
		}
		// A transport error after dispatch is ambiguous. Never replay a
		// request once the server accepted it, including first-frame errors.
		delivery, retry := raccoonReplayEvidence(f, localFailure)
		executionAttempt.Complete(delivery, retry && !canceled && finishErr == nil)
		if !executionAttempt.CanRetry() {
			fail(e)
			return
		}
		st.finishTrafficAttempt(traffic.Counters{Completed: 1, Failures: 1, CreditUnknownRequests: 1})
		route.Tried[a.ID] = true
		last = e
	}
	body = upstream.WrapStreamBody(body, 0, policy.Idle, execution.Close)
	defer body.Close()
	reader, e := newRaccoonBillingStream(body, ref.Native, st)
	if e != nil {
		fail(e)
		return
	}
	stats := newChatStatsReaderSince(reader, st.start)
	stats.liveTraffic = h.cfg.Traffic
	output := upstream.NewChatOutput(doc, "")
	st.status = 200
	if stream {
		err = output.Stream(w, stats, false)
	} else {
		var response map[string]any
		response, err = output.Aggregate(stats)
		if err == nil && reader.Failure == nil {
			response["model"] = ref.Public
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
	if err == nil && reader.Failure == nil {
		if st.creditSource == "unknown" {
			if lease.Account.Free(ref.Native) {
				st.creditSource = "estimated"
			} else if rate := rt.Rates[ref.Native]; len(rate) == 3 && st.inputTokens > 0 && stats.hasOutputUsage && st.toks >= 0 && st.cacheRead <= st.inputTokens && (st.trafficCacheKnown || rate[0] == rate[1]) {
				p := CreditPolicy{InputPer1K: rate[0], CachedInputPer1K: rate[1], OutputPer1K: rate[2]}
				if v, ok := p.Estimate(st.inputTokens, st.toks, st.cacheRead); ok && validCreditValue(v) {
					st.creditsConsumed, st.creditSource = v, "estimated"
				}
			}
		}
		if route.Router != nil {
			route.Router.Observe(lease.Account.ID, route.Trace, st.inputTokens, st.cacheRead, lease.Predicted, st.trafficCacheKnown, max(0, st.ttfb-sent.Sub(st.start)), time.Since(sent))
		}
	}
	if err != nil || reader.Failure != nil {
		failure = reader.Failure
		if failure == nil {
			failure = rc.Fail(502, "raccoon_stream_error")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			aborted = true
		}
		st.status = failure.Status
		setRequestError(st, failure.Code, failure.Code)
		if !stream {
			writeOpenAIError(w, st.status, failure.Code, failure.Code)
		}
	}
}

// Observe billing at the frame boundary, before the provider replaces errors
// with safe messages. Wrapping the raw body would include scanner read-ahead,
// while observing only the sanitized stream loses first-frame and late costs.
func newRaccoonBillingStream(body io.Reader, native string, st *chatStat) (*rc.Stream, error) {
	return rc.NewStreamWithObserver(body, native, func(payload []byte) {
		var chunk sseStatsChunk
		if json.Unmarshal(payload, &chunk) != nil {
			return
		}
		if credits, ok := chunk.creditUsage(); ok {
			st.creditsConsumed, st.creditSource = credits, "upstream"
		}
	})
}

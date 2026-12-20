package server

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"time"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/promptguard"
	wb "workbuddy2api/internal/providers/workbuddy"
	"workbuddy2api/internal/traffic"
	"workbuddy2api/internal/upstream"
)

func (h *Handler) workBuddyChat(w http.ResponseWriter, r *http.Request, body []byte, bodyDoc map[string]any) {
	stream, _ := bodyDoc["stream"].(bool)

	// 请求级统计：出口即打一行表格日志（任何路径都会走到）。
	passthrough := h.requestPassthrough(r)
	st := newChatStatWithOptions(time.Now(), bodyDoc, stream, h.cfg.MetricsStore, h.cfg.RequestLogStore, h.currentCreditPolicy(), passthrough, r.URL.Path)
	st.workBuddyTiming = &workBuddyTiming{}
	st.bindExecution(r)
	execution := inference.NewRequest(r.Context(), h.cfg.MaxRotate, st.execution, 0)
	defer execution.Close()
	r = r.WithContext(execution.Context())
	st.completionStore = h.cfg.CompletionStore
	st.trafficResult, _ = r.Context().Value(trafficResultKey{}).(*trafficResult)
	// 影子扣减：成功请求的真实费用（upstream usage.credit 或费率估算）
	// 实时回写账号池，weightOf 的有效余额因子据此均衡组内消耗。
	if h.cfg.Pool != nil {
		st.chargeChecked = h.cfg.Pool.RecordChargeChecked
	}
	var route *chatRoute
	defer func() {
		if route != nil {
			st.queueWait = route.wait
		}
		st.done()
		if route != nil {
			route.log(st)
		}
	}()
	defer captureChatStat(r.Context(), st)
	defer finishPlaygroundStat(r, st)
	captureNormalized(r.Context(), body)
	// The upstream client canonicalizes public aliases before sending the body.
	// Use the same canonical ID for model-level routing/cooldowns so a limit
	// learned from kimi-k3-1 also applies to the upstream kimi-k3 request.
	routeModel := upstream.NormalizeModelID(st.model)
	output := observeWorkBuddyOutput(r, stream, routeModel)
	output.bindStat(st)

	tried := map[string]bool{}
	modelLimitStore, _ := h.cfg.MetricsStore.(workBuddyModelLimitStore)
	var lastErr error
	var lastKind upstream.ErrKind

	if h.cfg.Upstream == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", "upstream client is not configured")
		st.status = http.StatusServiceUnavailable
		return
	}
	resolved, identityErr := h.resolveSession(bodyDoc, r)
	if identityErr != nil {
		if errors.Is(identityErr, upstream.ErrInvalidToolHistory) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			st.status = http.StatusBadRequest
			setRequestError(st, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", identityErr.Error())
		st.status = http.StatusBadRequest
		return
	}
	r = withRequestSession(r, resolved)
	if h.cfg.Upstream.SharedConversationTrace {
		r = r.WithContext(upstream.WithChatTrace(r.Context(), resolved.Identity.Key))
	}
	preparedBody, err := h.preparePromptBody(bodyDoc, r)
	if err != nil {
		if errors.Is(err, upstream.ErrInvalidToolHistory) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			st.status = http.StatusBadRequest
			setRequestError(st, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		st.status = http.StatusBadRequest
		setRequestError(st, "invalid_request", err.Error())
		return
	}
	routingStarted := time.Now()
	var scopeAllow map[string]bool
	var riskDelay time.Duration
	var riskCode string
	readScope := func(ctx context.Context) (map[string]bool, error) {
		latest, err := h.workBuddyScopeContext(ctx, r)
		if err != nil {
			return nil, err
		}
		scopeAllow = latest
		var allow map[string]bool
		allow, riskDelay, riskCode, err = h.workBuddyDispatchAllow(ctx, latest)
		if err != nil {
			return nil, err
		}
		if riskDelay > 0 {
			return nil, errRiskHold
		}
		return allow, ctx.Err()
	}
	initialCtx, cancelInitial := context.WithDeadline(r.Context(), routingStarted.Add(cacheroute.MaxPinnedWait))
	dispatchAllow, scopeErr := readScope(initialCtx)
	cancelInitial()
	if scopeErr != nil {
		if errors.Is(scopeErr, errRiskHold) {
			writeChatRiskHold(w, st, riskDelay, riskCode)
		} else {
			route = &chatRoute{started: routingStarted, h: h, source: resolved.Identity.Source, model: routeModel, reason: "scope_unavailable", primaryEstimate: -1}
			route.rejectAdmission(w, r, st, scopeErr)
		}
		return
	}
	route = h.beginChatRouteAt(routingStarted, r, resolved.Identity, routeModel, bodyDoc, dispatchAllow)
	st.workBuddyTiming.addRouting(routingStarted, time.Now())
	route.recheck = func() (map[string]bool, error) {
		ctx, cancel := route.beforeSend(r.Context())
		defer cancel()
		return readScope(ctx)
	}

	// 在途租约：成功选中即占名额；函数出口（含成功 return 与 panic）统一释放。
	var heldUID string
	var heldAttempt *inference.Attempt
	var unknownCharge bool
	var knownCharge bool
	var chargeAmount float64
	finishHeld := func() (inference.Outcome, inference.Outcome) {
		if heldUID == "" {
			return inference.NotApplicable, inference.NotApplicable
		}
		uid, attempt := heldUID, heldAttempt
		s, released := attempt.Finish(func() (inference.Outcome, inference.Outcome) {
			settlement := inference.NotApplicable
			if unknownCharge || knownCharge {
				settlement = inference.Confirmed
				if h.cfg.Pool.RecordChargeChecked(uid, chargeAmount, knownCharge) != nil {
					settlement = inference.Unknown
				}
			}
			release := inference.Confirmed
			if route.release(uid) != nil {
				release = inference.Unknown
			}
			return settlement, release
		})
		heldUID = ""
		return s, released
	}
	st.releaseChecked = func() inference.Outcome { _, released := finishHeld(); return released }
	// Failed attempts release capacity; only a genuine health transition
	// permits migration. Busy/transport retries preserve the primary.
	fail := func() {
		counters := traffic.Counters{Completed: 1, Failures: 1, CreditUnknownRequests: 1}
		if knownCharge {
			counters.CreditsUpstream, counters.CreditUnknownRequests = chargeAmount, 0
		}
		finishHeld()
		st.finishTrafficAttempt(counters)
	}

	// A concurrent request can exhaust the pinned account between the slot
	// grant and the last dispatch check. Only a proven non-send can retry.
	retryBeforeSend := func(attempt *inference.Attempt, err error) bool {
		exhausted := errors.Is(err, errPinExhausted)
		attempt.Complete(accountpolicy.NotSent, exhausted)
		finishHeld()
		if !exhausted || !attempt.CanRetry() {
			return false
		}
		route.exhaustedPin = route.pinnedUID
		return true
	}

	for {
		attempt, beginErr := execution.Begin()
		if beginErr != nil {
			if !errors.Is(beginErr, inference.ErrReplayStopped) {
				st.status = http.StatusRequestTimeout
				setRequestError(st, "request_cancelled", beginErr.Error())
				writeOpenAIError(w, st.status, "request_cancelled", beginErr.Error())
				return
			}
			break
		}
		routingStarted = time.Now()
		acct, routeErr := route.acquire(r.Context(), tried, dispatchAllow)
		st.workBuddyTiming.addRouting(routingStarted, time.Now())
		if routeErr != nil {
			if errors.Is(routeErr, errRiskHold) {
				writeChatRiskHold(w, st, riskDelay, riskCode)
			} else {
				route.rejectAdmission(w, r, st, routeErr)
			}
			return
		}
		if acct == nil {
			st.status = http.StatusServiceUnavailable
			break
		}
		heldUID, heldAttempt, unknownCharge, knownCharge, chargeAmount = acct.UID, attempt, false, false, 0
		if scopeFromRequest(r).kind == "playground" {
			ctx, cancel := route.beforeSend(r.Context())
			selected, err := h.workBuddyScopeContext(ctx, r)
			cancel()
			if err != nil {
				route.rejectAdmission(w, r, st, err)
				return
			}
			if !selected[acct.UID] {
				finishHeld()
				writeOpenAIError(w, http.StatusConflict, "account_scope_changed", "selected account scope changed; reload options and retry")
				st.status = http.StatusConflict
				return
			}
		}
		st.uid = acct.UID
		st.region = acct.Region()
		tried[acct.UID] = true

		// token 临近过期 → 先 refresh（失败冷却换号）
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			// Check before refresh I/O. Without refresh the check immediately below
			// covers the same grant. Actual sends still reauthorize after proxy setup.
			if h.workBuddyRiskBlocked(w, st, acct) {
				return
			}

			if err := route.authorize(r, acct); err != nil {
				if errors.Is(err, errPinExhausted) && retryBeforeSend(attempt, err) {
					continue
				}
				route.rejectAdmission(w, r, st, err)
				return
			}
			beforeRefresh := acct.Snapshot()
			refreshCtx := r.Context()
			if route.pinnedUID != "" {
				refreshCtx = upstream.WithChatProxyDeadline(refreshCtx, route.pinDeadline())
			}
			persisted, err := h.cfg.Upstream.RefreshForDispatch(refreshCtx, acct)
			if err != nil {
				// Client cancellation is not an account failure. Return before
				// applying refresh penalties or attempting another account; the
				// request's deferred release returns its in-flight lease.
				if ctxErr := r.Context().Err(); ctxErr != nil {
					writeOpenAIError(w, http.StatusRequestTimeout, "request_cancelled", ctxErr.Error())
					st.status = http.StatusRequestTimeout
					setRequestError(st, "request_cancelled", ctxErr.Error())
					return
				}
				if route.pinExpired() {
					attempt.Complete(accountpolicy.NotSent, false)
					finishHeld()
					break
				}
				lastErr = err
				var ue *upstream.Error
				switch {
				case errors.As(err, &ue) && (ue.Kind == upstream.ErrSessionDead || ue.Kind == upstream.ErrAccountDisabled):
					h.cfg.Pool.DisableIfCurrent(acct, beforeRefresh, "refresh rejected: "+ue.Kind.String())
				case errors.As(err, &ue) && ue.Kind == upstream.ErrUnauthorized:
					// The refresh itself was rejected; isolate without immediately
					// sending the same refresh a second time in the background.
					if id, ok := h.cfg.Pool.BeginAuthRecovery(acct, authRecoveryCooldown); ok {
						h.cfg.Pool.FinishAuthRecovery(acct, id, "")
					}
				case errors.Is(err, upstream.ErrRefreshInterrupted):
					// Another request owned a canceled shared refresh. This
					// is not an account or credential failure.
				case errors.Is(err, upstream.ErrNoProxyNode):
					// 代理池没有可用节点：换号重试（别的 region 可能还有节点），
					// 但不喂熔断——账号本身没问题，代理恢复后应立即可用。
				default:
					h.cfg.Pool.NoteError(acct.UID)
				}
				attempt.Complete(accountpolicy.NotSent, true)
				fail()
				continue
			}
			if !persisted {
				if err := acct.SaveAtomic(); err != nil {
					log.Printf("chat refresh uid=%s: save auth failed: %v", acct.UID, err)
				}
			}
		}

		// Refresh may have waited for another writer. Recheck just before dispatch.
		if h.workBuddyRiskBlocked(w, st, acct) {
			return
		}
		if err := route.authorize(r, acct); err != nil {
			if errors.Is(err, errPinExhausted) && retryBeforeSend(attempt, err) {
				continue
			}
			route.rejectAdmission(w, r, st, err)
			return
		}
		// 时长策略按请求类型分流：流式走 Stream（默认不限总时长 + 守空闲），
		// 非流式仍用整个请求的上限。二者语义不同，不能共用一个超时。
		policy := h.cfg.Upstream.RequestPolicy(stream)
		sent := time.Now()
		st.workBuddyTiming.begin(sent)
		attemptCtx := h.beginTrafficAttemptWithGroups(r.Context(), st, acct.UID, acct.Nickname, sent, route.accountGroups)
		attemptCtx = captureAttemptContext(attemptCtx, acct.UID)
		var rc io.ReadCloser
		var status int
		var respBody []byte
		var upstreamHeaders http.Header
		var admitted bool
		var gateErr error
		if route.pinnedUID != "" {
			attemptCtx = upstream.WithChatProxyDeadline(attemptCtx, route.pinDeadline())
		}
		attemptCtx = upstream.WithChatAdmission(attemptCtx, func(reqCtx context.Context) error {
			gateErr = attempt.CheckAuthorization(func() error {
				return route.authorize(r.WithContext(reqCtx), acct)
			})
			return gateErr
		}, func() error {
			if route.pinExpired() {
				gateErr = errPinDeadline
				return gateErr
			}
			st.workBuddyTiming.admit(time.Now())
			admitted = true
			st.upstreamAttempts++
			return nil
		})
		terr := attempt.Dispatch(nil, func() error {
			var err error
			rc, status, respBody, upstreamHeaders, err = h.cfg.Upstream.ChatStreamPreparedWithPolicy(attemptCtx, acct, preparedBody, policy)
			return err
		})
		st.workBuddyTiming.finishHTTP(time.Now(), status)
		if terr != nil && !admitted && !st.execution.OutputStarted() && (gateErr != nil || route.pinExpired() || r.Context().Err() != nil) {
			retry := retryBeforeSend(attempt, gateErr)
			st.finishTrafficAttempt(traffic.Counters{Completed: 1, Failures: 1})
			if retry {
				continue
			}
			if gateErr == nil {
				gateErr = errPinDeadline
			}
			route.rejectAdmission(w, r, st, gateErr)
			return
		}
		if terr != nil && !admitted && (attempt.Sends() == 0 || errors.Is(terr, pool.ErrRouteScopeRevoked) || errors.Is(terr, inference.ErrReplayStopped) || r.Context().Err() != nil) {
			if st.execution.OutputStarted() {
				st.status = http.StatusBadGateway
				setRequestError(st, "inference_replay_stopped", "output already started; dispatch was stopped")
				return
			}
			if errors.Is(terr, pool.ErrRouteScopeRevoked) {
				rejectScope(w, st)
			} else {
				st.status = http.StatusRequestTimeout
				setRequestError(st, "request_cancelled", terr.Error())
				writeOpenAIError(w, st.status, "request_cancelled", terr.Error())
			}
			return
		}
		upstream.CopyResponseIDHeaders(w.Header(), upstreamHeaders)
		upstreamHeaderID := upstream.ResponseIDFromHeader(upstreamHeaders)
		if upstreamHeaderID != "" {
			st.id = upstreamHeaderID
		}
		if terr != nil {
			// A lost response does not prove that the upstream skipped inference.
			delivery := accountpolicy.Uncertain
			if !admitted {
				delivery = accountpolicy.NotSent
			} else {
				unknownCharge = true
			}
			attempt.Complete(delivery, !admitted && errors.Is(terr, upstream.ErrNoProxyNode))
			fail()
			if attempt.CanRetry() {
				continue
			}
			st.status = http.StatusServiceUnavailable
			code := "upstream_result_unknown"
			if !admitted {
				code = "upstream_request_not_sent"
				if errors.Is(terr, upstream.ErrNoProxyNode) {
					code = "proxy_unavailable"
				}
			}
			setRequestError(st, code, code)
			writeOpenAIError(w, st.status, code, code)
			return
		}
		modelLimit := workBuddyModelLimitObservation{store: modelLimitStore, uid: acct.UID, model: st.model}
		if status >= 400 {
			modelLimit.observe(respBody, true)
			if h.cfg.PromptGuard != nil && promptguard.IsBlocked(status, respBody) {
				h.capturePrompt(routeModel, acct.UID, body, bodyDoc, scopeFromRequest(r), scopeAllow)
			}
			st.status = status
			if status >= 500 {
				st.status = http.StatusServiceUnavailable
			}
			bodyText := string(respBody)
			class := wb.ClassifyResponse(status, respBody)
			kind := class.Kind
			delivery, retry := class.Delivery, class.AllowsRetry
			if credit, ok := workBuddyResponseCredit(respBody); ok {
				knownCharge, chargeAmount = true, credit
				st.creditsConsumed, st.creditSource = credit, "upstream"
				retry = false
			}
			attempt.Complete(delivery, retry)
			unknownCharge = delivery == accountpolicy.Uncertain && !knownCharge
			if class.WAF {
				// Unstructured 403s are egress evidence, never evidence that
				// credentials should be disabled. Stop amplification on the
				// second distinct UID; no permanent account penalty is applied.
				lastKind = upstream.ErrNone
				lastErr = &upstream.Error{Kind: upstream.ErrClient, Status: status, Msg: bodyText}
				setRequestError(st, "upstream_waf_block", "upstream returned an unstructured 403")
				active := h.waf.noteWAF(acct.UID)
				fail()
				if active {
					writeChatRiskHold(w, st, h.waf.remaining(), "upstream_waf_hold")
					return
				}
				if attempt.CanRetry() {
					if err := h.waitWAFRetry(r.Context()); err != nil {
						writeOpenAIError(w, http.StatusRequestTimeout, "request_cancelled", err.Error())
						st.status = http.StatusRequestTimeout
						setRequestError(st, "request_cancelled", err.Error())
						return
					}
					continue
				}
				writeOpenAIError(w, status, "upstream_waf_block", "upstream returned an unstructured 403")
				return
			}
			lastKind = kind
			setRequestError(st, kind.String(), bodyText)
			lastErr = &upstream.Error{Kind: kind, Status: status, Msg: bodyText}
			healthy := 0
			if class.AccountRestriction {
				healthy = h.regionHealthy(acct.Region())
			}
			if class.CreditExhausted && !knownCharge {
				h.cfg.Pool.ConfirmCreditExhaustion(acct.UID)
			} else {
				h.applyErrorPolicy(acct.UID, routeModel, kind, bodyText)
			}
			if kind == upstream.ErrAccountDisabled {
				// An explicit account restriction is a stop signal for this
				// request. Do not expose another account to the same payload.
				h.noteAccountRestriction(acct, bodyText, healthy)
				fail()
				writeOpenAIError(w, status, "upstream_account_restricted", bodyText)
				setRequestError(st, "upstream_account_restricted", bodyText)
				return
			}
			if knownCharge {
				fail()
				writeOpenAIError(w, st.status, "upstream_billed_error", bodyText)
				setRequestError(st, "upstream_billed_error", bodyText)
				return
			}
			if kind == upstream.ErrUnauthorized {
				h.recoverUnauthorized(acct)
				fail()
				continue
			}
			if kind == upstream.ErrRiskFlag {
				// Unexplained 11140 retains its existing strike/rotation policy;
				// explicit request-illegal/account restrictions stopped above.
				fail()
				continue
			}
			if kind == upstream.ErrClient {
				fail()
				// 确定性 body 级 4xx（11128 首条须 system、11101 tool_choice 形态、
				// 11148 工具序列断裂等）：同一 body 换号重发必然复现同样错误，
				// 还会在上游按会话累积状态的场景下进一步污染会话。直接透传，
				// 让客户端看到真实原因。账号侧不罚（applyErrorPolicy 对 ErrClient
				// 本就只换号不喂熔断）。
				break
			}
			fail()
			if delivery == accountpolicy.Uncertain {
				// Preserve the service-level cooldown response without selecting
				// a second account when a generic 429 gives no dispatch evidence.
				if status == http.StatusTooManyRequests {
					st.status = http.StatusServiceUnavailable
				}
				writeOpenAIError(w, st.status, "upstream_result_unknown", "upstream result is unknown; request was not replayed")
				setRequestError(st, "upstream_result_unknown", "upstream result is unknown; request was not replayed")
				return
			}
			if class.CreditExhausted && route.pinnedUID == acct.UID && attempt.CanRetry() {
				route.exhaustedPin = acct.UID
			}
			continue
		}
		attempt.Complete(accountpolicy.Started, false)
		if h.cfg.PromptGuard != nil && rc != nil {
			rc = &promptErrorReader{ReadCloser: rc, blocked: func() { h.capturePrompt(routeModel, acct.UID, body, bodyDoc, scopeFromRequest(r), scopeAllow) }}
		}
		var firstDenial []byte
		rc, firstDenial = inspectFirstWorkBuddyResponse(rc, upstreamHeaders.Get("Content-Type"), modelLimit)
		if firstDenial != nil {
			rc.Close()
			if credit, ok := workBuddyResponseCredit(firstDenial); ok {
				knownCharge, chargeAmount = true, credit
				st.creditsConsumed, st.creditSource = credit, "upstream"
			}
			bodyText := string(firstDenial)
			healthy := h.regionHealthy(acct.Region())
			h.applyErrorPolicy(acct.UID, routeModel, upstream.ErrAccountDisabled, bodyText)
			h.noteAccountRestriction(acct, bodyText, healthy)
			fail()
			st.status = http.StatusForbidden
			setRequestError(st, "upstream_account_restricted", bodyText)
			writeOpenAIError(w, http.StatusForbidden, "upstream_account_restricted", bodyText)
			return
		}
		st.chargePossible = true
		var streamDenial string
		rc = &chatRestrictionReader{ReadCloser: rc, denied: func(bodyText string) {
			streamDenial = bodyText
			healthy := h.regionHealthy(acct.Region())
			h.applyErrorPolicy(acct.UID, routeModel, upstream.ErrAccountDisabled, bodyText)
			h.noteAccountRestriction(acct, bodyText, healthy)
		}}
		if stream {
			// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
			st.status = http.StatusOK
			w = output.chatWriter(w, passthrough)
			stats := newChatStatsReaderSince(rc, st.start)
			stats.modelLimit = modelLimit
			stats.liveTraffic = h.cfg.Traffic
			streamErr := upstream.NewChatOutput(bodyDoc, upstreamHeaderID).Stream(w, stats, passthrough)
			st.rawTerminal = stats.rawOutcome()
			st.streamSwitchOK = stats.sawSentinel && stats.sawChoice && !stats.unparsedFrame
			st.ttfb = stats.TTFB()
			st.workBuddyTiming.firstFrame(st.start, stats.TTFB())
			st.toks, _ = stats.Tokens()
			st.inputTokens, st.toks, st.totalTokens, st.cacheRead, st.cacheWrite, st.toolCalls = stats.UsageStats()
			st.trafficCacheKnown = stats.CacheUsageKnown()
			if _, ok := stats.Tokens(); !ok {
				st.toks = -1
			}
			if credits, ok := stats.CreditUsage(); ok {
				st.creditsConsumed = credits
				st.creditSource = "upstream"
			}
			if responseID := stats.ResponseID(); responseID != "" {
				st.id = responseID
			}
			rc.Close()
			if streamErr != nil {
				st.status = http.StatusBadGateway
				setRequestError(st, "upstream_stream_error", streamErr.Error())
				if streamDenial != "" {
					setRequestError(st, "upstream_account_restricted", streamDenial)
				}
				log.Printf("chat_stream model=%s: %v", st.model, streamErr)
				return
			}
			h.cfg.Pool.NoteSuccess(acct.UID)
			route.success(st, sent, stats.CacheUsageKnown())
			if h.cacheRouter != nil && st.streamSwitchOK && st.upstreamAttempts == 1 && route.wait == 0 {
				uid := acct.UID
				output.onSuccess(func(first time.Duration) {
					h.cacheRouter.ObserveFirstOutput(uid, routeModel, first)
				})
			}
			st.status = http.StatusOK
			st.errorCode = ""
			st.errorMessage = ""
			return
		}
		aggregateStats := newChatStatsReaderSince(rc, st.start)
		aggregateStats.modelLimit = modelLimit
		aggregateStats.liveTraffic = h.cfg.Traffic
		resp, err := upstream.NewChatOutput(bodyDoc, upstreamHeaderID).Aggregate(aggregateStats)
		st.workBuddyTiming.firstFrame(st.start, aggregateStats.TTFB())
		if v, ok := aggregateStats.CreditUsage(); ok {
			st.creditsConsumed, st.creditSource = v, "upstream"
		}
		rc.Close()
		if err != nil {
			// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
			if streamDenial != "" {
				writeOpenAIError(w, http.StatusForbidden, "upstream_account_restricted", streamDenial)
				st.status = http.StatusForbidden
				setRequestError(st, "upstream_account_restricted", streamDenial)
				return
			}
			writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", err.Error())
			st.status = http.StatusBadGateway
			setRequestError(st, "upstream_parse", err.Error())
			return
		}
		usageStats(resp, st)
		st.trafficCacheKnown = cacheUsagePresent(resp)
		if responseID := upstream.ResponseID(resp); responseID != "" {
			st.id = responseID
			if w.Header().Get("X-Request-Id") == "" {
				w.Header().Set("X-Request-Id", responseID)
			}
		}
		writeChatAggregate(w, resp)
		h.cfg.Pool.NoteSuccess(acct.UID)
		route.success(st, sent, cacheUsagePresent(resp))
		st.status = http.StatusOK
		st.errorCode = ""
		st.errorMessage = ""
		st.toks = completionTokens(resp)
		return
	}
	if finishPlaygroundError(w, r, st, lastErr) {
		return
	}
	// A deterministic upstream 4xx (for example code=11128, which means the
	// first message must be system) is a request error, not an account-pool
	// outage. Preserve that status after rotation so clients can act on the
	// actual cause instead of receiving a misleading 503/no_healthy_account.
	if lastErr != nil && lastKind == upstream.ErrClient {
		if ue, ok := lastErr.(*upstream.Error); ok && ue.Status >= 400 && ue.Status < 500 {
			writeOpenAIError(w, ue.Status, "upstream_client_error", ue.Msg)
			st.status = ue.Status
			setRequestError(st, "upstream_client_error", ue.Msg)
			return
		}
	}
	if route.hasPinBudget() && lastErr == nil {
		route.rejectAdmission(w, r, st, errPinUnavailable)
		return
	}
	msg := "all accounts unavailable (cooling/disabled)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
	st.status = http.StatusServiceUnavailable
	setRequestError(st, "no_healthy_account", msg)
}

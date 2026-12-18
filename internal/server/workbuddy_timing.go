package server

import (
	"fmt"
	"time"
)

// workBuddyTiming contains only durations and stage boundaries. It is owned by
// the request goroutine, including the synchronous proxy observer. No body,
// credential, account ID or proxy address is retained here.
//
// Routing is cumulative across retries. All other stages describe the latest
// attempt, so a rejected or failed retry cannot inherit a previous first frame.
type workBuddyTiming struct {
	routing    time.Duration
	attempts   int
	ready      time.Time
	proxy      time.Time
	admitted   time.Time
	returned   time.Time
	frame      time.Time
	httpStatus int
}

func (t *workBuddyTiming) addRouting(start, end time.Time) {
	if t != nil && !end.Before(start) {
		t.routing += end.Sub(start)
	}
}

func (t *workBuddyTiming) begin(at time.Time) {
	if t == nil {
		return
	}
	t.attempts++
	t.ready = at
	t.proxy, t.admitted, t.returned, t.frame = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	t.httpStatus = 0
}

func (t *workBuddyTiming) selectedProxy(at time.Time) {
	if t != nil && !t.ready.IsZero() && t.proxy.IsZero() {
		t.proxy = at
	}
}

// admit is called only after the final authorization check following proxy
// selection. A route chosen for a revoked request is not an HTTP attempt.
func (t *workBuddyTiming) admit(at time.Time) {
	if t != nil && !t.ready.IsZero() && !t.proxy.IsZero() && t.admitted.IsZero() {
		t.admitted = at
	}
}

func (t *workBuddyTiming) finishHTTP(at time.Time, status int) {
	if t != nil && !t.admitted.IsZero() {
		t.returned, t.httpStatus = at, status
	}
}

// firstFrame uses the same first-data observation as chatStatsReader for both
// streaming and aggregated requests. It does not change public TTFB semantics.
func (t *workBuddyTiming) firstFrame(requestStart time.Time, observed time.Duration) {
	if t == nil || observed <= 0 || t.admitted.IsZero() || t.httpStatus < 200 || t.httpStatus >= 300 || !t.frame.IsZero() {
		return
	}
	at := requestStart.Add(observed)
	if !at.Before(t.admitted) && !at.Before(t.returned) {
		t.frame = at
	}
}

func stageMillis(start, end time.Time) int64 {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return -1
	}
	return end.Sub(start).Milliseconds()
}

// proxy_ready includes attempt setup, upstream request preparation and route
// selection. http_return covers the HTTP call and upstream response handling,
// including error-body reads; it is not a pure response-header duration.
// first_frame is admission to the parser's first data frame, not client output.
// A missing boundary is -1; a measured sub-millisecond duration is 0.
func (t *workBuddyTiming) logFields(requestStart time.Time) string {
	if t == nil {
		return ""
	}
	return fmt.Sprintf(" routing_total_ms=%d timing_attempts=%d timing_scope=last_attempt attempt_start_ms=%d proxy_ready_ms=%d dispatch_check_ms=%d http_return_ms=%d first_frame_ms=%d",
		t.routing.Milliseconds(), t.attempts, stageMillis(requestStart, t.ready), stageMillis(t.ready, t.proxy), stageMillis(t.proxy, t.admitted), stageMillis(t.admitted, t.returned), stageMillis(t.admitted, t.frame))
}

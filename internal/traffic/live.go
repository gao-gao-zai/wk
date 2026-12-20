package traffic

import (
	"sync"
	"time"
)

const (
	liveHistorySeconds = 3600
	liveWindowSeconds  = 60
	// Preserve the window preceding the oldest point, with one minute of room
	// for new writes while a reader reconstructs the retained history.
	liveRawSeconds = liveHistorySeconds + 2*liveWindowSeconds
)

// LivePoint describes a completed second of site-wide client traffic. At is the
// UTC Unix timestamp at the start of that second. Concurrency is measured at
// the end of the second. All other metrics cover that second and the preceding
// 59 seconds. An average or rate is nil when its denominator is zero.
type LivePoint struct {
	At                    int64    `json:"at"`
	RPM                   int64    `json:"rpm"`
	TPM                   int64    `json:"tpm"`
	CurrentConcurrency    int64    `json:"current_concurrency"`
	AverageTTFB           *float64 `json:"avg_ttfb_ms"`
	AverageLatency        *float64 `json:"avg_latency_ms"`
	CacheRate             *float64 `json:"cache_rate"`
	SuccessRate           *float64 `json:"success_rate"`
	Completed             int64    `json:"completed"`
	Successes             int64    `json:"successes"`
	Failures              int64    `json:"failures"`
	CreditsConsumed       float64  `json:"credits_consumed"`
	CreditUnknownRequests int64    `json:"credit_unknown_requests"`
	InputTokens           int64    `json:"input_tokens"`
	OutputTokens          int64    `json:"output_tokens"`
}

type liveTotals struct {
	requests, completed, successes, failures int64
	inputTokens, outputTokens, totalTokens   int64
	cacheReadTokens, cacheInputTokens        int64
	creditUnknownRequests, ttfbSamples       int64
	ttfbMillis, latencyMillis, credits       float64
}

func (c *liveTotals) accumulate(other liveTotals, sign int64) {
	c.requests += sign * other.requests
	c.completed += sign * other.completed
	c.successes += sign * other.successes
	c.failures += sign * other.failures
	c.inputTokens += sign * other.inputTokens
	c.outputTokens += sign * other.outputTokens
	c.totalTokens += sign * other.totalTokens
	c.cacheReadTokens += sign * other.cacheReadTokens
	c.cacheInputTokens += sign * other.cacheInputTokens
	c.creditUnknownRequests += sign * other.creditUnknownRequests
	c.ttfbSamples += sign * other.ttfbSamples
	c.ttfbMillis += float64(sign) * other.ttfbMillis
	c.latencyMillis += float64(sign) * other.latencyMillis
	c.credits += float64(sign) * other.credits
}

type liveConcurrency struct {
	at     int64
	active int64
	valid  bool
}

type liveSecond struct {
	liveConcurrency
	totals liveTotals
}

type liveSample struct {
	point   LivePoint
	values  [4]float64 // TTFB, latency, cache rate, success rate
	present [4]bool
}

type liveTracker struct {
	// Request-path writes touch at most one slot. Readers also keep their
	// critical sections bounded, even when rebuilding an hour of points.
	eventsMu  sync.Mutex
	seconds   [liveRawSeconds]liveSecond
	latest    liveConcurrency
	evicted   liveConcurrency
	closedAt  int64
	hasClosed bool

	pointsMu      sync.Mutex
	points        [liveHistorySeconds]liveSample
	firstPoint    int64
	lastPoint     int64
	hasPoints     bool
	rolling       liveTotals
	activeAtPoint int64
}

func liveIndex(at, size int64) int64 {
	idx := at % size
	if idx < 0 {
		idx += size
	}
	return idx
}

// eventSecond requires eventsMu. Move wall-clock regressions to the next open
// second so later readers see the same values for already published points.
func (l *liveTracker) eventSecond(at int64, change int64) *liveSecond {
	if l.hasClosed {
		at = max(at, l.closedAt+1)
	}
	if l.latest.valid {
		at = max(at, l.latest.at)
	}
	s := &l.seconds[liveIndex(at, liveRawSeconds)]
	if !s.valid || s.at != at {
		if s.valid && (!l.evicted.valid || s.at > l.evicted.at) {
			l.evicted = s.liveConcurrency
		}
		*s = liveSecond{liveConcurrency: liveConcurrency{at: at, valid: true}}
	}
	s.active = l.latest.active + change
	l.latest = s.liveConcurrency
	return s
}

func (l *liveTracker) begin(at int64) {
	l.eventsMu.Lock()
	l.eventSecond(at, 1).totals.requests++
	l.eventsMu.Unlock()
}

func (l *liveTracker) end(at int64, c Counters) {
	l.eventsMu.Lock()
	counts := &l.eventSecond(at, -1).totals
	counts.completed += c.Completed
	counts.successes += c.Successes
	counts.failures += c.Failures
	counts.inputTokens += c.InputTokens
	counts.outputTokens += c.OutputTokens
	counts.totalTokens += c.TotalTokens
	if c.CacheInputTokens > 0 {
		counts.cacheReadTokens += c.CacheReadTokens
		counts.cacheInputTokens += c.CacheInputTokens
	}
	counts.creditUnknownRequests += c.CreditUnknownRequests
	counts.latencyMillis += c.LatencyMillis
	counts.credits += c.CreditsUpstream + c.CreditsEstimated
	l.eventsMu.Unlock()
}

// ObserveFirstToken records a client request's end-to-end first-token latency
// when the token arrives. Call once per client request.
func (t *Tracker) ObserveFirstToken(elapsed time.Duration) {
	if elapsed < 0 {
		return
	}
	l := &t.live
	l.eventsMu.Lock()
	counts := &l.eventSecond(t.now().Unix(), 0).totals
	counts.ttfbSamples++
	counts.ttfbMillis += float64(elapsed) / float64(time.Millisecond)
	l.eventsMu.Unlock()
}

func (l *liveTracker) second(at int64) liveSecond {
	l.eventsMu.Lock()
	s := l.seconds[liveIndex(at, liveRawSeconds)]
	l.eventsMu.Unlock()
	if !s.valid || s.at != at {
		return liveSecond{}
	}
	return s
}

func (l *liveTracker) concurrencyBefore(at int64) int64 {
	l.eventsMu.Lock()
	latest := l.latest
	l.eventsMu.Unlock()
	if !latest.valid || latest.at < at {
		return latest.active
	}
	// An idle interval can start with a request that was opened before the
	// retained raw window. Find the last known concurrency before the interval.
	var previous liveConcurrency
	const batch = 32
	for i := 0; i < len(l.seconds); i += batch {
		l.eventsMu.Lock()
		for j := i; j < min(i+batch, len(l.seconds)); j++ {
			s := l.seconds[j].liveConcurrency
			if s.valid && s.at < at && (!previous.valid || s.at > previous.at) {
				previous = s
			}
		}
		l.eventsMu.Unlock()
	}
	l.eventsMu.Lock()
	evicted := l.evicted
	l.eventsMu.Unlock()
	if evicted.valid && evicted.at < at && (!previous.valid || evicted.at > previous.at) {
		previous = evicted
	}
	return previous.active
}

func (l *liveTracker) appendPoints(start, end int64) {
	if l.hasPoints && l.lastPoint >= end {
		return
	}
	l.eventsMu.Lock()
	l.closedAt, l.hasClosed = end, true
	l.eventsMu.Unlock()

	next := l.lastPoint + 1
	if !l.hasPoints || next < start {
		l.firstPoint, next = start, start
		l.activeAtPoint = l.concurrencyBefore(start)
		l.rolling = liveTotals{}
		for at := start - liveWindowSeconds; at < start; at++ {
			l.rolling.accumulate(l.second(at).totals, 1)
		}
	}
	for at := next; at <= end; at++ {
		l.rolling.accumulate(l.second(at-liveWindowSeconds).totals, -1)
		s := l.second(at)
		l.rolling.accumulate(s.totals, 1)
		if s.valid {
			l.activeAtPoint = s.active
		}
		l.points[liveIndex(at, liveHistorySeconds)] = l.rolling.sample(at, l.activeAtPoint)
	}
	l.firstPoint = max(l.firstPoint, start)
	l.lastPoint, l.hasPoints = end, true
}

func (c *liveTotals) sample(at, active int64) liveSample {
	s := liveSample{point: LivePoint{
		At: at, RPM: c.requests, TPM: c.totalTokens, CurrentConcurrency: active,
		Completed: c.completed, Successes: c.successes, Failures: c.failures,
		CreditUnknownRequests: c.creditUnknownRequests,
		InputTokens:           c.inputTokens, OutputTokens: c.outputTokens,
	}}
	if c.ttfbSamples > 0 {
		s.values[0], s.present[0] = max(c.ttfbMillis, 0)/float64(c.ttfbSamples), true
	} else {
		c.ttfbMillis = 0
	}
	if c.completed > 0 {
		s.values[1], s.present[1] = max(c.latencyMillis, 0)/float64(c.completed), true
		s.values[3], s.present[3] = livePercentage(c.successes, c.completed), true
		s.point.CreditsConsumed = max(c.credits, 0)
	} else {
		c.latencyMillis, c.credits = 0, 0
	}
	if c.cacheInputTokens > 0 {
		s.values[2], s.present[2] = livePercentage(c.cacheReadTokens, c.cacheInputTokens), true
	}
	return s
}

func livePercentage(numerator, denominator int64) float64 {
	return min(max(float64(numerator)*100/float64(denominator), 0), 100)
}

// LivePoints returns completed points in ascending order from the last hour,
// beginning no earlier than tracker startup. A nonzero since excludes points at
// or before that Unix second. Pass the current collection clock time as now.
// Callers own the returned points, including their optional values.
func (t *Tracker) LivePoints(now time.Time, since int64) []LivePoint {
	end := now.Unix() - 1
	start := max(t.started.Unix(), end-liveHistorySeconds+1)
	if end < start || since != 0 && since >= end {
		return []LivePoint{}
	}
	l := &t.live
	l.pointsMu.Lock()
	defer l.pointsMu.Unlock()
	l.appendPoints(start, end)
	start = max(start, l.firstPoint)
	if since != 0 {
		start = max(start, since+1)
	}
	if end < start {
		return []LivePoint{}
	}
	points := make([]LivePoint, end-start+1)
	var values [][4]float64
	for i := range points {
		s := &l.points[liveIndex(start+int64(i), liveHistorySeconds)]
		points[i] = s.point
		if s.present == [4]bool{} {
			continue
		}
		if values == nil {
			values = make([][4]float64, len(points))
		}
		values[i] = s.values
		fields := [4]**float64{&points[i].AverageTTFB, &points[i].AverageLatency, &points[i].CacheRate, &points[i].SuccessRate}
		for j, field := range fields {
			if s.present[j] {
				*field = &values[i][j]
			}
		}
	}
	return points
}

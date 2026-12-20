package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/traffic"
)

// Each long-lived SSE connection also occupies a shared gateway request slot.
const maxMonitorClients = 8

// At most one publisher per supported window. Clients have a single pending
// frame; no client writes (or reads from the database) on an inference path.
type trafficMonitor struct {
	mu     sync.Mutex
	groups map[time.Duration]*trafficFeed
	count  int
}

type trafficFeed struct {
	clients map[chan *trafficFrame]struct{}
	cancel  context.CancelFunc
}

type trafficEvent struct {
	Point    traffic.LivePoint   `json:"point"`
	History  []traffic.LivePoint `json:"history,omitempty"`
	Snapshot *traffic.Snapshot   `json:"snapshot,omitempty"`
	Delta    *traffic.Snapshot   `json:"delta,omitempty"`
	Error    string              `json:"error,omitempty"`
}

type trafficFrame struct {
	event            trafficEvent
	full             *traffic.Snapshot
	seq              uint64
	regular, initial sync.Once
	wire, bootstrap  []byte
}

func encodeEvent(event trafficEvent) []byte {
	b, err := json.Marshal(event)
	if err != nil {
		return nil
	}
	return append(append([]byte("data: "), b...), '\n', '\n')
}

func (f *trafficFrame) payload(t *traffic.Tracker, reset bool) []byte {
	if reset {
		f.initial.Do(func() {
			e := f.event
			e.Snapshot, e.Delta = f.full, nil
			e.History = t.LivePoints(time.Unix(e.Point.At+1, 0), 0)
			f.bootstrap = encodeEvent(e)
		})
		return f.bootstrap
	}
	f.regular.Do(func() { f.wire = encodeEvent(f.event) })
	return f.wire
}

func (h *Handler) subscribeTraffic(window time.Duration) (<-chan *trafficFrame, func()) {
	m := &h.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count >= maxMonitorClients {
		return nil, nil
	}
	if m.groups == nil {
		m.groups = make(map[time.Duration]*trafficFeed)
	}
	g := m.groups[window]
	if g == nil {
		ctx, cancel := context.WithCancel(context.Background())
		g = &trafficFeed{clients: make(map[chan *trafficFrame]struct{}), cancel: cancel}
		m.groups[window] = g
		go h.runTrafficFeed(ctx, g, window)
	}
	ch := make(chan *trafficFrame, 1)
	g.clients[ch] = struct{}{}
	m.count++
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := g.clients[ch]; !ok {
			return
		}
		delete(g.clients, ch)
		m.count--
		if len(g.clients) == 0 {
			delete(m.groups, window)
			g.cancel()
		}
	}
}

func (m *trafficMonitor) publish(g *trafficFeed, f *trafficFrame) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range g.clients {
		select {
		case <-ch:
		default:
		}
		ch <- f // one producer, one slot, readers only remove frames
	}
}

// The two averages use elapsed time as denominator. The browser updates
// those on unchanged rows from the new interval, without sending idle rows.
func trafficDelta(prev, next *traffic.Snapshot) *traffic.Snapshot {
	if prev == nil {
		return nil
	}
	old := make(map[[2]string]traffic.Row, len(prev.Rows))
	for _, r := range prev.Rows {
		old[[2]string{r.Dimension, r.ID}] = r
	}
	d := *next
	d.Rows = []traffic.Row{}
	for _, r := range next.Rows {
		key := [2]string{r.Dimension, r.ID}
		p, ok := old[key]
		if !ok || p.Entity != r.Entity || p.Counters != r.Counters || p.CurrentConcurrency != r.CurrentConcurrency || p.RPM != r.RPM {
			d.Rows = append(d.Rows, r)
		}
		delete(old, key)
	}
	if len(old) > 0 {
		return nil
	} // discard rows which aged out of the window
	return &d
}

type windowResult struct {
	snapshot *traffic.Snapshot
	err      error
}

// Window queries run separately so that even a cold 30-day scan or a failed
// database cannot pause the live charts. There is never a backlog of jobs.
func (h *Handler) runTrafficFeed(ctx context.Context, g *trafficFeed, window time.Duration) {
	reader := h.cfg.Traffic.NewWindowReader(window)
	var inventory []traffic.Entity
	var inventoryAt time.Time
	var nextRead time.Time
	var pending <-chan windowResult
	read := func() {
		if pending != nil || time.Now().Before(nextRead) {
			return
		}
		done, ok := lifecycle.Default.Enter()
		if !ok {
			return
		}
		result := make(chan windowResult, 1)
		pending = result
		go func() {
			defer done()
			queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			s, err := reader.Next(queryCtx)
			if err == nil {
				if time.Since(inventoryAt) >= time.Minute {
					inventory = h.trafficInventory()
					inventoryAt = time.Now()
				}
				includeIdleTraffic(&s, inventory)
			}
			result <- windowResult{&s, err}
		}()
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var seq uint64
	lastAt := time.Now().Unix() - 2
	var last, ready *traffic.Snapshot
	var message string
	read()
	for {
		select {
		case <-ctx.Done():
			return
		case v := <-pending:
			pending = nil
			switch {
			case v.err == nil:
				ready = v.snapshot
				message = ""
			case !errors.Is(v.err, traffic.ErrBusy):
				message = "历史统计读取失败，实时曲线仍在更新，稍后自动重试。"
				nextRead = time.Now().Add(10 * time.Second)
			}
		case <-tick.C:
			points := h.cfg.Traffic.LivePoints(time.Now(), lastAt)
			if len(points) > 0 {
				lastAt = points[len(points)-1].At
				e := trafficEvent{Point: points[len(points)-1], Error: message}
				if seq > 0 && len(points) > 1 {
					e.History = points
				}
				if ready != nil {
					e.Delta = trafficDelta(last, ready)
					if e.Delta == nil {
						e.Snapshot = ready
					}
					last, ready = ready, nil
				}
				seq++
				h.monitor.publish(g, &trafficFrame{event: e, full: last, seq: seq})
			}
			read()
		}
	}
}

func (h *Handler) trafficStream(w http.ResponseWriter, r *http.Request) {
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "24h"
	}
	duration, ok := trafficWindows[window]
	if !ok {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_window", "unsupported traffic window")
		return
	}
	// Overlap pauses background admission before draining management HTTP.
	// Let the browser reconnect to the new owner instead of holding the drain.
	if paused, _ := lifecycle.Default.Status(); paused {
		writeOpenAIError(w, http.StatusServiceUnavailable, "monitor_paused", "monitor paused during handoff")
		return
	}
	frames, stop := h.subscribeTraffic(duration)
	if stop == nil {
		writeOpenAIError(w, http.StatusTooManyRequests, "monitor_busy", "too many monitor sessions")
		return
	}
	defer stop()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	write := func(data []byte) bool {
		if len(data) == 0 {
			return false
		}
		_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := w.Write(data)
		return err == nil && rc.Flush() == nil
	}
	defer rc.SetWriteDeadline(time.Time{})
	if !write([]byte(": connected\n\n")) {
		return
	}
	// Bound management connections across session expiry and release drains.
	limit := time.NewTimer(5 * time.Minute)
	defer limit.Stop()
	check := time.NewTicker(30 * time.Second)
	defer check.Stop()
	var seq uint64
	for {
		select {
		case <-r.Context().Done():
			return
		case <-limit.C:
			return
		case <-check.C:
			if !h.authOK(r) {
				return
			}
		case f := <-frames:
			if paused, _ := lifecycle.Default.Status(); paused {
				return
			}
			if !write(f.payload(h.cfg.Traffic, seq == 0 || seq+1 != f.seq)) {
				return
			}
			seq = f.seq
		}
	}
}

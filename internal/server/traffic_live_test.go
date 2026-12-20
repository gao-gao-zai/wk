package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/traffic"
)

func TestTrafficStreamHTTP(t *testing.T) {
	h := newTestHandler(t, Config{})
	const path = "/admin/traffic/live?window="
	for _, tc := range []struct {
		handler http.Handler
		window  string
		want    int
	}{
		{h.Handler, "1h", 401}, {h, "invalid", 400},
	} {
		out := httptest.NewRecorder()
		tc.handler.ServeHTTP(out, httptest.NewRequest("GET", path+tc.window, nil))
		if out.Code != tc.want {
			t.Fatalf("status %d, want %d", out.Code, tc.want)
		}
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 8 * time.Second
	resp, err := client.Get(srv.URL + path + "1m")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %s", resp.Status)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 4<<20)
	read := func() trafficEvent {
		t.Helper()
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				var event trafficEvent
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					t.Fatal(err)
				}
				return event
			}
		}
		t.Fatalf("stream ended: %v", scanner.Err())
		return trafficEvent{}
	}
	first := read()
	if len(first.History) == 0 || first.History[len(first.History)-1].At != first.Point.At {
		t.Fatal("missing bootstrap")
	}
	if first.Snapshot == nil {
		first = read()
	}
	if first.Snapshot == nil {
		t.Fatal("missing initial snapshot")
	}
	h.cfg.Traffic.Begin(traffic.Entity{Dimension: "total", ID: "all"}).End(traffic.Counters{Completed: 1, Successes: 1})
	for i := 0; i < 4; i++ {
		event := read()
		if event.Delta != nil && event.Point.RPM == 1 {
			for _, r := range event.Delta.Rows {
				if r.Dimension == "total" && r.Successes == 1 {
					return
				}
			}
		}
	}
	t.Fatal("incremental update missing")
}

type blockedTrafficStore struct {
	traffic.Store
	queries       atomic.Int32
	started, done chan struct{}
}

func (s *blockedTrafficStore) FirstSeen(context.Context) (time.Time, error) { return time.Time{}, nil }
func (s *blockedTrafficStore) Query(ctx context.Context, _, _ int64, _ string, _ int64) ([]traffic.Bucket, error) {
	if s.queries.Add(1) == 1 {
		close(s.started)
		defer close(s.done)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTrafficStreamBlockedHistoryAndSlowReaders(t *testing.T) {
	store := &blockedTrafficStore{started: make(chan struct{}), done: make(chan struct{})}
	tracker := traffic.New(store)
	h := newTestHandler(t, Config{Traffic: tracker})
	active, stop := h.subscribeTraffic(time.Hour)
	defer stop()
	var slow <-chan *trafficFrame
	var stops []func()
	for i := 1; i < maxMonitorClients; i++ {
		ch, cancel := h.subscribeTraffic(time.Hour)
		stops = append(stops, cancel)
		defer cancel()
		slow = ch
	}
	if _, cancel := h.subscribeTraffic(time.Hour); cancel != nil {
		cancel()
		t.Fatal("viewer limit ignored")
	}
	select {
	case <-store.started:
	case <-time.After(2 * time.Second):
		t.Fatal("query not started")
	}
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			tracker.Begin(traffic.Entity{Dimension: "total", ID: "all"}).End(traffic.Counters{Completed: 1, Successes: 1})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("traffic blocked on history")
	}
	var f *trafficFrame
	for i := 0; i < 2; i++ {
		select {
		case f = <-active:
		case <-time.After(3 * time.Second):
			t.Fatal("no live tick")
		}
	}
	if f.event.Point.Completed != 1000 || f.event.Snapshot != nil || store.queries.Load() != 1 {
		t.Fatalf("blocked history: %+v, queries=%d", f.event, store.queries.Load())
	}
	h.monitor.mu.Lock()
	latest := <-slow
	h.monitor.mu.Unlock()
	if latest.seq < f.seq || len(latest.payload(tracker, true)) == 0 {
		t.Fatal("slow reader missed latest frame")
	}
	for _, cancel := range stops {
		cancel()
	}
	stop()
	select {
	case <-store.done:
	case <-time.After(time.Second):
		t.Fatal("query not cancelled")
	}
}

func TestTrafficStreamReleasesManagementOnPause(t *testing.T) {
	h := newTestHandler(t, Config{})
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Get(srv.URL + "/admin/traffic/live")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	lifecycle.Default.Pause()
	defer lifecycle.Default.Resume()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("stream did not drain: %v", err)
	}
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("GET", "/admin/traffic/live", nil))
	if out.Code != http.StatusServiceUnavailable {
		t.Fatalf("new stream admitted while paused: %d", out.Code)
	}
}

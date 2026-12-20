package traffic

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type countedWindowStore struct {
	memoryStore
	queries int
}

func (s *countedWindowStore) Query(ctx context.Context, from, to int64, run string, overlay int64) ([]Bucket, error) {
	s.queries++
	return s.memoryStore.Query(ctx, from, to, run, overlay)
}

func TestWindowReaderOverlay(t *testing.T) {
	now := time.Unix(602, 0)
	store := &countedWindowStore{}
	tracker := NewWithClock(store, func() time.Time { return now })
	reader := tracker.NewWindowReader(time.Hour)
	ctx := context.Background()
	entity := Entity{Dimension: "total", ID: "all"}
	a := tracker.Begin(entity)
	next := func(queries int) Snapshot {
		t.Helper()
		got, err := reader.Next(ctx)
		if err != nil || store.queries != queries {
			t.Fatalf("queries=%d, expected %d, err=%v", store.queries, queries, err)
		}
		return got
	}
	now = time.Unix(605, 0)
	next(1)
	tracker.Begin(entity).End(Counters{Completed: 1, Successes: 1})
	now = time.Unix(610, 0)
	r := rowFor(t, next(1), "total", "all")
	if r.Requests != 2 || r.RPM != 2 || r.CurrentConcurrency != 1 || r.Completed != 1 || r.PeakConcurrency != 2 {
		t.Fatalf("stale %+v", r)
	}
	near(t, r.ConcurrencySeconds, 8)
	// Saturating the history reader budget must not block warm windows.
	for i := 0; i < cap(tracker.liveReads); i++ {
		tracker.liveReads <- struct{}{}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tracker.NewWindowReader(time.Minute).Next(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal("cold read ignored the global limit or cancellation")
	}
	if _, err := reader.Next(cancelled); err != nil {
		t.Fatal("warm window should not need a history slot")
	}
	for len(tracker.liveReads) > 0 {
		<-tracker.liveReads
	}
	now = time.Unix(663, 0)
	before := next(2)
	if err := tracker.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	after := next(3)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("flush changed live totals: %+v %+v", before, after)
	}
	r = rowFor(t, after, "total", "all")
	if r.RPM != 1 || r.Requests != 2 {
		t.Fatalf("bad minute rollover: %+v", r)
	}
	near(t, r.ConcurrencySeconds, 61)
	a.End(Counters{Completed: 1, Failures: 1})
	now = now.Add(time.Second)
	got := next(3)
	want, err := tracker.Snapshot(ctx, time.Hour)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("live=%+v snapshot=%+v err=%v", got, want, err)
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if _, err := reader.Next(ctx); !errors.Is(err, ErrBusy) {
		t.Fatal("contended tick must be skipped")
	}
}

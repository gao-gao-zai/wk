package traffic

import (
	"context"
	"errors"
	"testing"
	"time"
)

type historyFixture struct {
	memoryStore
	scans int
}

func (f *historyFixture) Query(ctx context.Context, since, until int64, run string, overlay int64) ([]Bucket, error) {
	if until-since > 3600 {
		f.scans++
	}
	return f.memoryStore.Query(ctx, since, until, run, overlay)
}

func TestHistoryRefreshKeepsEdgesAndOverlayLive(t *testing.T) {
	now := time.Unix(48*3600+600, 0)
	origin := now.Unix()
	store := &historyFixture{}
	entity := Entity{Dimension: "total", ID: "all"}
	save := func(at int64, n int64) {
		t.Helper()
		if err := store.Save(context.Background(), "previous", time.Unix(0, 0), now, []Bucket{{
			Minute: at, Entity: entity, Counters: Counters{Requests: n, PeakConcurrency: n},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	save(origin-86400, 1)
	save(25*3600, 2)
	save(48*3600-60, 3)
	save(48*3600, 4)
	tracker := NewWithClock(store, func() time.Time { return now })
	check := func(count, peak, active int64, scans int) {
		t.Helper()
		s, err := tracker.Snapshot(context.Background(), 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		r := rowFor(t, s, "total", "all")
		if r.Requests != count || r.PeakConcurrency != peak || r.CurrentConcurrency != active || store.scans != scans {
			t.Fatalf("row=%+v scans=%d", r, store.scans)
		}
	}
	check(10, 4, 0, 1)
	now = now.Add(time.Minute)
	save(origin, 5)
	lease := tracker.Begin(entity)
	if err := tracker.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	check(15, 5, 1, 1)
	lease.End(Counters{Completed: 1})
	save(25*3600, 6) // late data from a previous process
	now = now.Add(5 * time.Minute)
	check(19, 6, 0, 2)
	now = now.Add(time.Hour)
	if err := tracker.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	check(13, 5, 0, 3)
}

func TestHistoryCanceledWaitAndFailedScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := historyBlock{loading: make(chan struct{})}
	if _, err := b.load(ctx, 1, 2, 3, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting on other query: %v", err)
	}
	close(b.loading)
	b.loading = nil
	failure := errors.New("store unavailable")
	if _, err := b.load(context.Background(), 1, 2, 3, func(int64, int64) ([]Bucket, error) {
		return nil, failure
	}); !errors.Is(err, failure) {
		t.Fatalf("failed scan: %v", err)
	}
	if rows, err := b.load(context.Background(), 1, 2, 4, func(int64, int64) ([]Bucket, error) {
		return []Bucket{{Minute: 1}}, nil
	}); err != nil || len(rows) != 1 {
		t.Fatalf("retry: %v %v", rows, err)
	}
}

package traffic

import (
	"context"
	"errors"
	"sort"
	"time"
)

// WindowReader belongs to one window publisher, never to individual clients.
// The database part of the window changes at minute boundaries or when the
// tracker commits closed buckets. Never cache the in-memory overlay.
type WindowReader struct {
	tracker         *Tracker
	window          time.Duration
	minute, overlay int64
	first           time.Time
	saved           []Bucket
	states          []windowState
	buffer          []Bucket
}

type windowState struct {
	Entity
	active int64
	rpm    int
	last   time.Time
}

func (t *Tracker) NewWindowReader(window time.Duration) *WindowReader {
	return &WindowReader{tracker: t, window: window}
}

// ErrBusy means the publisher should skip this tick. Never queue a live
// sampler behind a writer, or copy an unbounded failed-flush backlog.
var ErrBusy = errors.New("traffic sampler busy")
var errBacklog = errors.New("traffic snapshot exceeds live sampling budget")

func (w *WindowReader) capture() (time.Time, int64, error) {
	t := w.tracker
	if !t.mu.TryLock() {
		return time.Time{}, 0, ErrBusy
	}
	ns, nb := len(t.states), len(t.buckets)
	if ns > 16384 || nb > 32768 {
		t.mu.Unlock()
		return time.Time{}, 0, errBacklog
	}
	if cap(w.states) < ns || cap(w.buffer) < nb {
		t.mu.Unlock()
		w.states = make([]windowState, 0, ns+64)
		w.buffer = make([]Bucket, 0, nb+128)
		if !t.mu.TryLock() {
			return time.Time{}, 0, ErrBusy
		}
		if len(t.states) > cap(w.states) || len(t.buckets) > cap(w.buffer) {
			t.mu.Unlock()
			return time.Time{}, 0, ErrBusy
		}
	}
	now := t.now()
	cutoff := now.Add(-time.Minute)
	overlay := now.Unix() / 60 * 60
	w.states = w.states[:0]
	w.buffer = w.buffer[:0]
	for _, s := range t.states {
		first := sort.Search(len(s.starts), func(i int) bool { return s.starts[i].After(cutoff) })
		w.states = append(w.states, windowState{s.entity, s.active, len(s.starts) - first, s.last})
	}
	for _, b := range t.buckets {
		overlay = min(overlay, b.Minute)
		w.buffer = append(w.buffer, *b)
	}
	t.mu.Unlock()
	return now, overlay, nil
}

// Next is called serially. Querying, sorting and allocating rows never hold
// the tracker lock. A flush racing with a read cannot duplicate a minute:
// Query excludes this run from the captured overlay boundary onwards.
func (w *WindowReader) Next(ctx context.Context) (Snapshot, error) {
	now, overlay, err := w.capture()
	if err != nil {
		return Snapshot{}, err
	}
	t := w.tracker
	minute := now.Unix() / 60 * 60
	since := now.Add(-min(w.window, Retention)).Unix() / 60 * 60
	if w.first.IsZero() || minute != w.minute || overlay != w.overlay {
		first := t.started
		var saved []Bucket
		if t.store != nil {
			// Only cold history reads compete for these slots. Inference, flushes
			// and warm in-memory refreshes never wait on this semaphore.
			select {
			case t.liveReads <- struct{}{}:
				defer func() { <-t.liveReads }()
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
			seen, err := t.store.FirstSeen(ctx)
			if err != nil {
				return Snapshot{}, err
			}
			if !seen.IsZero() && seen.Before(first) {
				first = seen
			}
			saved, err = t.historyRows(ctx, w.window, since, now.Unix(), overlay)
			if err != nil {
				return Snapshot{}, err
			}
		}
		w.first, w.saved, w.minute, w.overlay = first, saved, minute, overlay
	}
	start := time.Unix(since, 0)
	effective := start
	if w.first.After(start) {
		effective = w.first
	}
	result := Snapshot{Since: since, Until: now.Unix(), CollectionStartedAt: w.first.Unix(), EffectiveSince: effective.Unix(), Partial: w.first.After(start), Persistence: "memory", RetentionDays: 30, Rows: []Row{}}
	if t.store != nil {
		result.Persistence = "database"
	}
	rows := make(map[entityKey]*Row, len(w.states))
	for _, s := range w.states {
		r := &Row{Entity: s.Entity, RPM: s.rpm, CurrentConcurrency: s.active}
		// Include in-flight time without mutating the next persistence flush.
		if s.active > 0 {
			last := s.last
			if last.Before(start) {
				last = start
			}
			r.ConcurrencySeconds = max(0, now.Sub(last).Seconds()) * float64(s.active)
			if now.After(last) {
				r.PeakConcurrency = s.active
			}
		}
		rows[keyOf(s.Entity)] = r
	}
	for i, part := range [][]Bucket{w.buffer, w.saved} {
		for _, b := range part {
			if i == 0 && b.Minute < since {
				continue
			}
			k := keyOf(b.Entity)
			if rows[k] == nil {
				rows[k] = &Row{Entity: b.Entity}
			}
			rows[k].Counters.Add(b.Counters)
		}
	}
	return finishSnapshot(result, rows, max(now.Sub(effective).Seconds(), 0.001)), nil
}

package traffic

import (
	"context"
	"sync"
	"time"
)

// Cache only the closed interior of long windows. The first and last
// partial hours slide with each poll and must always be read live.
type historyBlock struct {
	mu         sync.Mutex
	start, end int64
	readAt     int64
	rows       []Bucket
	loading    chan struct{}
}

func (t *Tracker) historyRows(ctx context.Context, window time.Duration, since, until, overlay int64) ([]Bucket, error) {
	var block *historyBlock
	switch window {
	case 6 * time.Hour:
		block = &t.history[0]
	case 24 * time.Hour:
		block = &t.history[1]
	case 7 * 24 * time.Hour:
		block = &t.history[2]
	case Retention:
		block = &t.history[3]
	}
	query := func(from, to int64) ([]Bucket, error) {
		return t.store.Query(ctx, from, to, t.runID, overlay)
	}
	// Leave at least a minute for a retiring instance to flush. A delayed
	// local flush can move the overlay further back; never cache across it.
	start := (since/3600 + 1) * 3600
	end := (until - 60) / 3600 * 3600
	if block == nil || start >= end || overlay < end {
		return query(since, until)
	}
	middle, err := block.load(ctx, start, end, until, query)
	if err != nil {
		return nil, err
	}
	tail, err := query(end, until)
	if err != nil {
		return nil, err
	}
	head, err := query(since, start-1)
	if err != nil {
		return nil, err
	}
	// Snapshot sums disjoint ranges by entity; put recent names first.
	return append(append(tail, middle...), head...), nil
}

func (b *historyBlock) load(ctx context.Context, start, end, now int64, query func(int64, int64) ([]Bucket, error)) ([]Bucket, error) {
	for {
		b.mu.Lock()
		// Revisit even closed hours in case another process recovered and
		// persisted a backlog. Live RPM and concurrency never use this cache.
		if b.start == start && b.end == end && now >= b.readAt && now-b.readAt < 300 {
			rows := b.rows
			b.mu.Unlock()
			return rows, nil
		}
		if wait := b.loading; wait != nil {
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-wait:
				continue
			}
		}
		b.loading = make(chan struct{})
		b.mu.Unlock()

		rows, err := query(start, end-1)
		b.mu.Lock()
		if err == nil {
			b.start, b.end, b.readAt, b.rows = start, end, now, rows
		}
		close(b.loading)
		b.loading = nil
		b.mu.Unlock()
		return rows, err
	}
}

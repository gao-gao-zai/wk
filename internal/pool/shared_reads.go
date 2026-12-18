package pool

import "sync"

// Only pure projections of pool state may join a batch. There is no cache
// or timer. The leader seals the batch BEFORE opening the PostgreSQL
// transaction. A later reader always observes another authority transaction.
// Reservations, queue changes and settlement never enter this path.
type sharedReads struct {
	mu      sync.Mutex
	pending *readBatch
}

type readBatch struct {
	queries []func()
	done    chan struct{}
}

func (p *Pool) readCurrent(query func()) {
	s := p.shared.Load()
	if s == nil {
		p.mu.RLock()
		defer p.mu.RUnlock()
		query()
		return
	}
	q := &s.reads
	q.mu.Lock()
	if b := q.pending; b != nil {
		b.queries = append(b.queries, query)
		q.mu.Unlock()
		<-b.done
		return
	}
	b := &readBatch{queries: []func(){query}, done: make(chan struct{})}
	q.pending = b
	q.mu.Unlock()

	// Do not hold q.mu while waiting for writers. Readers are released only
	// after commit, so all callers can check the same shared failure fence.
	p.mu.local.Lock()
	q.mu.Lock()
	q.pending = nil
	q.mu.Unlock()
	defer close(b.done)
	p.mu.beginLocked()
	defer p.mu.RUnlock()
	for _, read := range b.queries {
		read()
	}
}

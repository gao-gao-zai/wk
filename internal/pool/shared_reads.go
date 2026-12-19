package pool

import (
	"context"
	"sync"
)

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
	ctx     context.Context
	cancel  context.CancelFunc
	readers int
	err     error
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
		b.readers++
		q.mu.Unlock()
		<-b.done
		return
	}
	b := &readBatch{queries: []func(){query}, done: make(chan struct{}), readers: 1}
	q.pending = b
	q.mu.Unlock()
	p.runReadBatch(q, b)
}

// A cancelable projection may outlive its caller. Its inputs must be an
// immutable snapshot, and its result must only be read after a successful wait.
func (p *Pool) readCurrentContext(ctx context.Context, query func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := p.shared.Load()
	if s == nil {
		if err := p.mu.lockContext(ctx); err != nil {
			return err
		}
		defer p.mu.RUnlock()
		query()
		return ctx.Err()
	}
	q := &s.reads
	q.mu.Lock()
	b := q.pending
	leader := b == nil
	if leader {
		readCtx, cancel := context.WithCancel(context.Background())
		b = &readBatch{done: make(chan struct{}), ctx: readCtx, cancel: cancel}
		q.pending = b
	}
	b.readers++
	b.queries = append(b.queries, func() {
		if ctx.Err() == nil {
			query()
		}
	})
	q.mu.Unlock()
	if leader {
		go p.runReadBatch(q, b)
	}
	select {
	case <-b.done:
		if b.err != nil {
			return b.err
		}
		return ctx.Err()
	case <-ctx.Done():
		q.mu.Lock()
		b.readers--
		if b.readers == 0 && b.cancel != nil {
			if q.pending == b {
				q.pending = nil
			}
			b.cancel()
		}
		q.mu.Unlock()
		return ctx.Err()
	}
}

func (p *Pool) runReadBatch(q *sharedReads, b *readBatch) {
	defer close(b.done)
	// Do not hold q.mu while waiting for writers. Readers are released only
	// after commit, so all callers can check the same shared failure fence.
	if b.ctx == nil {
		p.mu.local.Lock()
	} else {
		defer b.cancel()
		if b.err = p.mu.lockLocalContext(b.ctx); b.err != nil {
			return
		}
	}
	q.mu.Lock()
	if q.pending == b {
		q.pending = nil
	}
	q.mu.Unlock()
	if b.ctx == nil {
		p.mu.beginLocked()
	} else if b.err = p.shared.Load().beginContext(p, b.ctx); b.err != nil {
		p.mu.local.Unlock()
		return
	}
	defer p.mu.RUnlock()
	for _, read := range b.queries {
		read()
	}
}

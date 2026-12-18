package pool

import (
	"context"
	"sync"
)

// displayReads queues one short credential-reference capture behind authority
// users. Callers may cancel independently while the single pending worker waits
// in sync.Mutex.Lock, rather than competing with busy writers via TryLock.
// A sealed batch is never reused by later calls; this is not a display cache.
type displayReads struct {
	mu      sync.Mutex
	pending *displayCredentialBatch
}

type displayCredentialBatch struct {
	done    chan struct{}
	readers int               // guarded by displayReads.mu
	entries map[string]*entry // immutable after done closes; restoreAt replaces the view map
}

func (p *Pool) displayCredentials(ctx context.Context) (map[string]*entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q := &p.displayReads
	q.mu.Lock()
	b := q.pending
	if b == nil {
		b = &displayCredentialBatch{done: make(chan struct{})}
		q.pending = b
		go p.captureDisplayCredentials(b)
	}
	b.readers++
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		b.readers--
		q.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return b.entries, nil
	}
}

func (p *Pool) captureDisplayCredentials(b *displayCredentialBatch) {
	// Never open a shared authority transaction here: only the local mapping
	// and credential generations are needed. A timed-out batch stays pending
	// until it obtains the mutex, bounding blocked workers even if every caller
	// cancels while an authority transaction retains the mutex.
	p.mu.local.Lock()
	q := &p.displayReads
	q.mu.Lock()
	q.pending = nil // seal before capture; later calls need their own capture
	needed := b.readers != 0
	q.mu.Unlock()
	if needed {
		b.entries = make(map[string]*entry, len(p.byUID))
		for uid, e := range p.byUID {
			b.entries[uid] = &entry{a: e.a, credentialGeneration: e.credentialGeneration}
		}
	}
	p.mu.local.Unlock()
	close(b.done)
}

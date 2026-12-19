package session

import (
	"context"
	"errors"
	"time"

	"workbuddy2api/internal/coordination"
)

// LookupRoute reads both identity formats without rewriting the whole shared
// binding table. This is a hint only. Admission rechecks under the writer lock.
func (r *Router) LookupRoute(ctx context.Context, key, legacy string) (current, prior Lease, err error) {
	if r.cfg.Authority != nil {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		raw, err := r.cfg.Authority.View(ctx, "session/bindings")
		if err != nil {
			return Lease{}, Lease{}, err
		}
		r, err = r.sharedRouter(raw)
		if err != nil {
			return Lease{}, Lease{}, err
		}
	}
	current, _ = r.LookupLease(key)
	if current.UID == "" {
		prior, _ = r.LookupLease(legacy)
	}
	return current, prior, nil
}

// BindNewRoute is called only with the pool locked. A valid binding created
// since lookup wins, even if its account is full. In that case the caller
// must resume the normal sticky/queue path without taking a second slot.
func (r *Router) BindNewRoute(ctx context.Context, tx *coordination.Tx, key, legacy, uid string, healthy func(string) bool) (Lease, error) {
	if tx != nil {
		owner, _ := r.cfg.Authority.(*coordination.Store)
		raw, err := tx.LockBindings(owner)
		if err != nil {
			return Lease{}, err
		}
		r, err = r.sharedRouter(raw)
		if err != nil {
			return Lease{}, err
		}
	} else if r.cfg.Authority != nil {
		return Lease{}, errors.New("shared bindings require a shared pool transaction")
	}

	key, legacy = r.normalizeKey(key), r.normalizeKey(legacy)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	now := time.Now()
	for _, k := range []string{key, legacy} {
		if e, ok := r.entries[k]; ok && !expired(e, now, r.cfg.TTL) {
			if healthy(e.Value) {
				return Lease{}, nil
			}
			// A current binding supersedes the legacy identity.
			break
		}
	}
	r.evictLocked(key, now)
	e := r.assignLocked(key, uid, now)
	if tx != nil {
		data, err := r.marshalShared()
		if err != nil {
			return Lease{}, err
		}
		if err = ctx.Err(); err != nil {
			return Lease{}, err
		}
		if err = tx.WriteRelated("session/bindings", data); err != nil {
			return Lease{}, err
		}
	}
	return Lease{uid, e.Version, key}, nil
}

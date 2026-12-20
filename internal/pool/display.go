package pool

import (
	"context"
	"errors"
	"sort"
	"time"
)

// DisplaySnapshot is informational. Admission, routing, health probes and
// account mutations must use the authoritative pool operations.
type DisplaySnapshot struct {
	Accounts                                        []Status
	Capacity                                        Capacity
	Total, Healthy, Cooling, Disabled, InFlightFull int
	Revision                                        int64
	SampledAt                                       time.Time
}

const displayMaxAge = 2 * time.Second

var ErrDisplayExpired = errors.New("pool display snapshot expired")

// ReadDisplay never performs authority maintenance. A failed/slow read returns
// an error rather than a cached or partly populated success. Its revision and
// sampled time apply to accounts, aggregate counts and capacity together.
func (p *Pool) ReadDisplay(ctx context.Context, model string) (DisplaySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return DisplaySnapshot{}, err
	}
	started := time.Now()
	if shared := p.shared.Load(); shared != nil {
		if err := p.SharedError(); err != nil {
			return DisplaySnapshot{}, err
		}
		readCtx, cancel := context.WithTimeout(ctx, displayMaxAge)
		defer cancel()
		var queryStart time.Time
		if shared.observe != nil {
			queryStart = time.Now()
		}
		row, err := shared.store.ReadSnapshot(readCtx, "pool/runtime", observationKey)
		if err != nil {
			return DisplaySnapshot{}, err
		}
		if shared.observe != nil {
			shared.observe("display-read", time.Since(queryStart), len(row.Value))
		}
		var state sharedState
		if err = shared.decodeState(row.Value, &state); err != nil {
			return DisplaySnapshot{}, err
		}
		if (state.Version != 1 && state.Version != 2) || state.Accounts == nil || state.Leases == nil {
			return DisplaySnapshot{}, errors.New("incompatible shared pool display state")
		}
		if _, err = decodeObservations(row.Related, &state); err != nil {
			return DisplaySnapshot{}, err
		}
		// Preserve only local credential references. Restore into a private view;
		// the authoritative pool is never replaced by an unlocked display read.
		view := New("")
		credentials, err := p.displayCredentials(readCtx)
		if err != nil {
			return DisplaySnapshot{}, err
		}
		view.byUID = credentials
		shared.restoreAt(view, state, row.SampledAt)
		out := view.displayLocked(model, row.Revision, row.SampledAt, true)
		if err = readCtx.Err(); err != nil {
			return DisplaySnapshot{}, err
		}
		if time.Since(started) > displayMaxAge {
			return DisplaySnapshot{}, ErrDisplayExpired
		}
		if err = p.SharedError(); err != nil {
			return DisplaySnapshot{}, err
		}
		return out, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, displayMaxAge)
	defer cancel()
	if err := p.mu.lockLocalContext(readCtx); err != nil {
		return DisplaySnapshot{}, err
	}
	out := p.displayLocked(model, int64(p.versionC), time.Now(), false)
	p.mu.local.Unlock()
	if err := ctx.Err(); err != nil {
		return DisplaySnapshot{}, err
	}
	if time.Since(started) > displayMaxAge {
		return DisplaySnapshot{}, ErrDisplayExpired
	}
	return out, nil
}

func (p *Pool) displayLocked(model string, revision int64, sampledAt time.Time, shared bool) DisplaySnapshot {
	out := DisplaySnapshot{Revision: revision, SampledAt: sampledAt, Capacity: p.capacityForModelLocked(normalizeModel(model), sampledAt)}
	uids := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out.Accounts = make([]Status, 0, len(uids))
	for _, uid := range uids {
		e := p.byUID[uid]
		out.Accounts = append(out.Accounts, p.statusOfAt(uid, e, sampledAt, shared))
		out.Total++
		switch {
		case e.disabled:
			out.Disabled++
		case !e.healthy(sampledAt):
			out.Cooling++
		default:
			out.Healthy++
			if p.inFlightFull(e) {
				out.InFlightFull++
			}
		}
	}
	return out
}

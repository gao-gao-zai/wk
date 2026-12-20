package main

import (
	"context"
	"errors"

	"workbuddy2api/internal/metricsstore"
)

func (m metricsAdapter) RecordModelLimit(uid, model string, at, reset int64) error {
	store, ok := m.store.(metricsstore.CycleStore)
	if !ok {
		return errors.New("model cycles unavailable")
	}
	return store.RecordModelLimit(uid, model, at, reset)
}

func (m metricsAdapter) QueryModelCycles(ctx context.Context, f metricsstore.CycleFilter) (metricsstore.CyclePage, error) {
	store, ok := m.store.(metricsstore.CycleStore)
	if !ok {
		return metricsstore.CyclePage{}, errors.New("model cycles unavailable")
	}
	return store.QueryModelCycles(ctx, f)
}

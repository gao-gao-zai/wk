package main

import (
	"context"
	"errors"

	"workbuddy2api/internal/metricsstore"
)

func (m metricsAdapter) QueryForecast(ctx context.Context, now int64, hours int) (metricsstore.ForecastData, error) {
	store, ok := m.store.(metricsstore.ForecastStore)
	if !ok {
		return metricsstore.ForecastData{}, errors.New("model forecast unavailable")
	}
	return store.QueryForecast(ctx, now, hours)
}

func (m metricsAdapter) SaveForecast(ctx context.Context, setting metricsstore.ForecastSetting) error {
	store, ok := m.store.(metricsstore.ForecastStore)
	if !ok {
		return errors.New("model forecast unavailable")
	}
	return store.SaveForecast(ctx, setting)
}

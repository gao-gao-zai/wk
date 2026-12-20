package main

import (
	"path/filepath"
	"testing"

	"workbuddy2api/internal/metricsstore"
	"workbuddy2api/internal/server"
)

func TestMetricsAdapterPreservesCacheReadKnown(t *testing.T) {
	store, err := metricsstore.Open(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	adapter := metricsAdapter{store: store}
	if err := adapter.RecordRequest(server.RequestLog{ID: "missing"}); err != nil {
		t.Fatal(err)
	}
	if err := adapter.RecordCompletion(server.RequestLog{ID: "zero", Status: 200, CacheReadKnown: true}, false); err != nil {
		t.Fatal(err)
	}
	rows, err := adapter.RecentRequests(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != "zero" || !rows[0].CacheReadKnown || rows[0].CacheReadTokens != 0 || rows[1].ID != "missing" || rows[1].CacheReadKnown {
		t.Fatalf("request logs lost the difference between zero and missing cache reads: %+v", rows)
	}
}

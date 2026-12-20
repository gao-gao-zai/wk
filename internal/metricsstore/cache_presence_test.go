package metricsstore

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestRequestCacheReadKnownMigration(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "metrics.db")
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		seedCacheReadLegacySchema(t, store.db)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		migrated, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer migrated.Close()
		checkCacheReadKnownWrites(t, migrated, migrated.db)
	})
	t.Run("Postgres", func(t *testing.T) {
		store := openCycleTestPostgres(t)
		seedCacheReadLegacySchema(t, store.db)
		if err := initPostgresSchema(t.Context(), store.db); err != nil {
			t.Fatal(err)
		}
		checkCacheReadKnownWrites(t, store, store.db)
	})
}

func seedCacheReadLegacySchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`ALTER TABLE request_logs DROP COLUMN cache_read_known`,
		`INSERT INTO request_logs(id, created_at, route, model, mode, status, cache_read_tokens)
		 VALUES ('legacy-zero', 1, '', 'glm', 'sync', 200, 0), ('legacy-positive', 2, '', 'glm', 'sync', 200, 8)`,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func checkCacheReadKnownWrites(t *testing.T, store Backend, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_logs(id, created_at, route, model, mode, status)
	 VALUES ('overlap-old-writer', 3, '', 'glm', 'sync', 200)`); err != nil {
		t.Fatal(err)
	}
	for _, record := range []RequestRecord{
		{ID: "direct-zero", CreatedAt: 4, CacheReadKnown: true},
		{ID: "direct-missing", CreatedAt: 5},
	} {
		if err := store.RecordRequest(record); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().Unix()
	record := RequestRecord{ID: "completion", CreatedAt: now, Status: 200, AccountUID: "test", Model: "glm", CacheReadKnown: true}
	if err := store.RecordCompletion(Snapshot{Requests: 1, Successes: 1, LastRequestUnix: now}, record); err != nil {
		t.Fatal(err)
	}
	var cycleStart int64
	if err := db.QueryRowContext(t.Context(), `SELECT cycle_start FROM request_logs WHERE id = 'completion'`).Scan(&cycleStart); err != nil {
		t.Fatal(err)
	}
	if cycleStart != now {
		t.Fatalf("completion cycle_start = %d, want %d", cycleStart, now)
	}

	rows, err := store.QueryRequests(RequestFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 {
		t.Fatalf("read %d request logs, want 6", len(rows))
	}
	for _, row := range rows {
		wantKnown := row.ID == "direct-zero" || row.ID == "completion"
		var wantTokens int64
		if row.ID == "legacy-positive" {
			wantTokens = 8
		}
		if row.CacheReadKnown != wantKnown || row.CacheReadTokens != wantTokens {
			t.Errorf("%s: cache read known=%v, tokens=%d, want %v/%d", row.ID, row.CacheReadKnown, row.CacheReadTokens, wantKnown, wantTokens)
		}
	}
}

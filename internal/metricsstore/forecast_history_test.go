package metricsstore

import (
	"database/sql"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestForecastHistoryAndLimits(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		store, err := Open(filepath.Join(t.TempDir(), "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		testForecastHistoryAndLimits(t, store, store.db, false)
	})
	t.Run("Postgres", func(t *testing.T) {
		store := openCycleTestPostgres(t)
		testForecastHistoryAndLimits(t, store, store.db, true)
	})
}

func testForecastHistoryAndLimits(t *testing.T, store forecastTestStore, db *sql.DB, pg bool) {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC).Unix() // Beijing noon.
	today := now - 12*3600
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, bindCycle(pg, query), args...); err != nil {
			t.Fatal(err)
		}
	}
	record := func(uid string, at, start, input, output, total int64, status int) {
		t.Helper()
		exec(`INSERT INTO request_logs(created_at,route,model,mode,status,account_uid,input_tokens,output_tokens,total_tokens,cycle_start)
			VALUES($1,'','glm','',$2,$3,$4,$5,$6,$7)`, at, status, uid, input, output, total, start)
	}
	reset := now - 100
	// Resets are independent of whether an account has balance or recent usage.
	for _, uid := range []string{"a", "dormant"} {
		exec(`INSERT INTO model_limits(observed_at,account_uid,model,started_at,ends_at,reset_at)
			VALUES($1,$2,'glm',$3,$4,$4)`, reset-20, uid, reset-86400, reset)
	}
	// Neither an invalid reset nor one that is still in the future is an anchor.
	exec(`INSERT INTO model_limits(observed_at,account_uid,model,started_at,ends_at,reset_at)
		VALUES($1,'invalid','glm',$1,$2,$2)`, now-30, now-40)
	exec(`INSERT INTO model_limits(observed_at,account_uid,model,started_at,ends_at,reset_at)
		VALUES($1,'future','glm',$1,$2,$2)`, now-30, now+10)
	record("a", now-86400, 0, 8, 2, 10, 200)
	record("a", today-1, 0, 18, 2, 20, 200)
	record("a", today, 0, 28, 2, 0, 200)            // Derivable total.
	record("a", reset-10, reset+1, 38, 2, 40, 200)  // Queued before reset, new cycle.
	record("a", now-5, reset-86400, 48, 2, 50, 200) // Late old-cycle completion.
	record("a", now, reset+1, 5, 5, 19, 200)        // Contradictory usage.
	record("a", now-86401, 0, 800, 200, 1000, 200)
	record("a", now+1, reset+1, 800, 200, 1000, 200)
	record("a", now, reset+1, 800, 200, 1000, 503)
	record("", now, 0, 8, 2, 10, 200)
	data, err := store.QueryForecast(ctx, now, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []ForecastHistory{{AccountUID: "a", Model: "glm", Tokens24: 150, TokensToday: 120,
		FirstAt: now - 86400, LastReset: reset, AfterResetFirst: reset + 1, AfterResetTokens: 40,
		Incomplete24: true, IncompleteToday: true, IncompleteAfterReset: true},
		{AccountUID: "dormant", Model: "glm", LastReset: reset}}
	if !reflect.DeepEqual(data.History, want) {
		t.Fatalf("history = %+v, want %+v", data.History, want)
	}
	if data.Earliest != now-86401 {
		t.Fatalf("earliest = %d", data.Earliest)
	}

	start := now - 90000
	cycleReset := start + 86400
	observed := cycleReset - 20
	for _, uid := range []string{"complete", "late", "missing", "truncated", "short"} {
		end := cycleReset
		if uid == "short" {
			end = start + 3600
		}
		exec(`INSERT INTO model_cycles(account_uid,model,started_at,ends_at,reset_at,requests,total_tokens,limit_count)
			VALUES($1,'glm',$2,$3,$3,2,100,1)`, uid, start, end)
		exec(`INSERT INTO model_limits(observed_at,account_uid,model,started_at,ends_at,reset_at,requests,total_tokens,limit_count)
			VALUES($1,$2,'glm',$3,$4,$4,2,100,1)`, end-20, uid, start, end)
		record(uid, start-10, start, 40, 10, 50, 200)
		if uid != "truncated" {
			if uid == "missing" {
				record(uid, start+10, start, 0, 0, 50, 200)
			} else {
				record(uid, start+10, start, 40, 10, 50, 200)
			}
		}
	}
	// Multiple 6004 observations must not multiply a single exhausted round.
	exec(`INSERT INTO model_limits(observed_at,account_uid,model,started_at,ends_at,reset_at,requests,total_tokens,limit_count)
		VALUES($1,'complete','glm',$2,$3,$3,2,100,2)`, observed+1, start, cycleReset)
	exec(`UPDATE model_cycles SET requests=3,total_tokens=150 WHERE account_uid='late'`)
	record("late", start+20, start, 40, 10, 50, 200)
	data, err = store.QueryForecast(ctx, now, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Limits) != 1 || data.Limits[0].AccountUID != "complete" || data.Limits[0].TotalTokens != 100 || data.Limits[0].ObservedAt != observed+1 {
		t.Fatalf("only complete, deduplicated and unchanged rounds can teach limits: %+v", data.Limits)
	}
	// A request that disappears through retention makes even a matching cycle
	// and immutable rejection snapshot insufficient evidence of completeness.
	exec(`DELETE FROM request_logs WHERE account_uid='complete' AND created_at=$1`, start-10)
	data, err = store.QueryForecast(ctx, now, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Limits) != 0 {
		t.Fatalf("truncated request history must invalidate quota learning: %+v", data.Limits)
	}
}

func TestForecastActualUsageWithoutCache(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		store, err := Open(filepath.Join(t.TempDir(), "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		testForecastActualUsageWithoutCache(t, store)
	})
	t.Run("Postgres", func(t *testing.T) {
		testForecastActualUsageWithoutCache(t, openCycleTestPostgres(t))
	})
}

func testForecastActualUsageWithoutCache(t *testing.T, store forecastTestStore) {
	t.Helper()
	now := time.Now().Unix()
	for _, r := range []RequestRecord{
		{Status: 200, InputTokens: 80, OutputTokens: 20, TotalTokens: 100, CreditsConsumed: 2},
		{Status: 299, InputTokens: 30, OutputTokens: 20, CreditsConsumed: 0},
		{Status: 503, InputTokens: 80, OutputTokens: 20, TotalTokens: 100, CreditsConsumed: 3},
		{Status: 200, TotalTokens: 100, CreditsConsumed: 4},
		{Status: 200, InputTokens: 80, OutputTokens: 20, TotalTokens: 101, CreditsConsumed: 5},
		{Status: 200, CreditsConsumed: 6},
		{Status: 200, InputTokens: 80, OutputTokens: 20, TotalTokens: 100, CreditsConsumed: math.Inf(1)},
		{Status: 200, InputTokens: -1, OutputTokens: 20, TotalTokens: 19, CreditsConsumed: 7},
	} {
		r.Model, r.AccountUID, r.CreatedAt, r.CreditSource = "glm", "a", now, "upstream"
		if err := store.RecordRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	data, err := store.QueryForecast(t.Context(), now, 24)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Samples) != 1 {
		t.Fatalf("samples: %+v", data.Samples)
	}
	s := data.Samples[0]
	if s.ActualTokens != 150 || s.ActualCredits != 2 || s.ActualRequests != 2 || s.PaidRequests != 0 || s.Credits != 27 {
		t.Fatalf("actual usage must accept unknown cache and keep failed charges separate: %+v", s)
	}
}

// Exercise the same read-only transaction as the admin endpoint with a busy
// day of synthetic logs. The disposable schema is shared only within this run.
func BenchmarkForecastDayPostgres(b *testing.B) {
	store := openCycleTestPostgres(b)
	now := time.Now().Unix()
	_, err := store.db.ExecContext(b.Context(), `INSERT INTO request_logs
		(created_at,route,model,mode,status,account_uid,input_tokens,output_tokens,total_tokens,
		cache_read_tokens,cache_read_known,credit_source,credits_consumed)
		SELECT CAST($1 AS BIGINT)-i*86400::bigint/200000,'','model-'||(i%11),'',200,'account-'||(i%115),
			1000,50,1050,800,1,'upstream',0.01 FROM generate_series(1,200000) AS i`, now)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := store.db.ExecContext(b.Context(), "ANALYZE request_logs"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		data, err := store.QueryForecast(b.Context(), now, 24)
		if err != nil || len(data.History) != 115*11 || len(data.Samples) != 11 {
			b.Fatalf("forecast rows: %d, models: %d, error: %v", len(data.History), len(data.Samples), err)
		}
	}
}

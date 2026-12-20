package metricsstore

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type forecastTestStore interface {
	ForecastStore
	RecordRequest(RequestRecord) error
	RecordCompletion(Snapshot, RequestRecord) error
}

func TestForecastStore(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		store, err := Open(filepath.Join(t.TempDir(), "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		testForecastStore(t, store, store.db, false)
	})
	t.Run("Postgres", func(t *testing.T) {
		store := openCycleTestPostgres(t)
		testForecastStore(t, store, store.db, true)
	})
}

func testForecastStore(t *testing.T, store forecastTestStore, db *sql.DB, pg bool) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().Unix()
	query := func(hours int) ForecastData {
		t.Helper()
		data, err := store.QueryForecast(ctx, now, hours)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if data := query(24); data.Since != now-86400 || data.Earliest != 0 || len(data.Cycles) != 0 || len(data.Samples) != 0 || len(data.Settings) != 0 || len(data.History) != 0 || len(data.Limits) != 0 {
		t.Fatalf("empty forecast: %+v", data)
	}

	save := func(setting ForecastSetting) {
		t.Helper()
		if err := store.SaveForecast(ctx, setting); err != nil {
			t.Fatal(err)
		}
	}
	save(ForecastSetting{Model: "glm", DailyTokens: 4000})
	save(ForecastSetting{Model: "glm", DailyTokens: 2000, Rates: []float64{.25, 0, .75}})
	save(ForecastSetting{Model: "other"})
	wantSettings := []ForecastSetting{{Model: "glm", DailyTokens: 2000, Rates: []float64{.25, 0, .75}}, {Model: "other"}}
	if data := query(1); !reflect.DeepEqual(data.Settings, wantSettings) {
		t.Fatalf("manual and automatic settings: %+v", data.Settings)
	}
	if err := store.SaveForecast(ctx, ForecastSetting{Model: "glm", Rates: []float64{}}); err == nil {
		t.Fatal("empty manual rates must be rejected")
	}
	save(ForecastSetting{Model: "glm"})
	if data := query(1); !reflect.DeepEqual(data.Settings, []ForecastSetting{{Model: "glm"}, {Model: "other"}}) {
		t.Fatalf("clearing manual rates and daily limit: %+v", data.Settings)
	}

	record := func(model, account, creditSource string, at int64, status int, total, input, cached, output int64, cacheKnown bool, credits float64) {
		t.Helper()
		if err := store.RecordRequest(RequestRecord{
			ID: "same-external-id", Model: model, AccountUID: account, CreditSource: creditSource, CreatedAt: at,
			Status: status, TotalTokens: total, InputTokens: input, CacheReadTokens: cached, OutputTokens: output,
			CacheReadKnown: cacheKnown, CreditsConsumed: credits,
		}); err != nil {
			t.Fatal(err)
		}
	}
	oldest := now - 7200
	record("codearts/glm", "a", "upstream", oldest, 200, 900, 700, 400, 200, false, 50)
	record("raccoon/glm", "a", "upstream", now, 200, 900, 700, 400, 200, false, 50)
	record("glm", "a", "upstream", now-3601, 200, 30, 20, 10, 5, false, .25) // Inconsistent total.
	record("glm", "a", "upstream", now-3600, 201, 200, 10, 18, 5, true, 0)   // Invalid cache length.
	record("glm", "b", "upstream", now, 200, 35, 25, 5, 10, false, 1.5)      // Positive historical cache.
	record("glm", "a", "estimated", now-10, 200, 100, 80, 50, 20, false, 10)
	record("glm", "b", "unknown", now-5, 200, 33, 22, -4, 11, true, 9)
	record("glm", "a", "upstream", now-4, 299, 0, 10, 5, 3, false, 8) // Derive missing total from input and output.
	record("glm", "a", "upstream", now, 300, 900, 700, 400, 200, true, 50)
	record("glm", "b", "upstream", now, 200, 0, 0, 0, 0, false, 2.25)
	record("glm", "a", "upstream", now, 200, 24, 20, 0, 4, true, 0) // Confirmed zero charge and cache.
	record("glm", "a", "estimated", now, 200, 17, 10, 0, 7, false, 5)
	record("glm", "a", "unknown", now, 200, 80, 0, 0, 0, true, 0) // Total-only usage.
	record("glm", "a", "unknown", now, 200, 0, 0, 0, 0, false, 0)
	record("glm", "a", "upstream", now, 200, 10, 4, 0, 6, true, -1)
	record("glm", "a", "upstream", now, 200, 10, 5, 0, 5, true, math.Inf(1))
	record("glm", "a", "upstream", now+1, 200, 900, 700, 400, 200, true, 50)
	record("failed", "a", "upstream", now, 503, 15, 10, 1, 5, false, 4)
	record("unbilled", "a", "estimated", now, 503, 15, 10, 1, 5, false, 3)
	record("other", "a", "", now, 200, 15, 10, 1, 5, false, 3)
	for _, model := range []string{"", "-", "unknown", "  ", "invalid\tmodel", strings.Repeat("a", 257), "CodeArts/glm"} {
		record(model, "a", "upstream", now, 200, 900, 700, 400, 200, false, 50)
	}

	insertCycle := func(uid string, started, ends, reset int64) {
		t.Helper()
		const q = `INSERT INTO model_cycles(account_uid,model,started_at,ends_at,reset_at,total_tokens,limit_count)
		VALUES ($1,'glm',$2,$3,$4,300,1)`
		if _, err := db.ExecContext(ctx, bindCycle(pg, q), uid, started, ends, reset); err != nil {
			t.Fatal(err)
		}
	}
	const activeCycles = 105
	for i := range activeCycles {
		insertCycle(fmt.Sprintf("a%03d", i), now-60, now+60, now+60)
	}
	insertCycle("expired", now-120, now, now)
	insertCycle("future", now+1, now+60, now+60)
	insertCycle("new", now, now+120, 0)

	short := query(1)
	wantShort := []ForecastSample{{
		Model: "failed", Credits: 4,
	}, {
		Model: "glm", Requests: 12, Total: 522, Input: 186, Cached: 60, Output: 71,
		KnownInput: 144, KnownRequests: 7,
		PaidRequests: 3, PaidInput: 55, PaidCached: 10, PaidOutput: 17, PaidCredits: 9.5,
		UnpricedRequests: 3, UnpricedInput: 89, UnpricedCached: 50, UnpricedOutput: 31,
		MissingRequests: 4, Credits: 61.75,
		ActualTokens: 72, ActualCredits: 9.5, ActualRequests: 3,
	}, {
		Model: "other", Requests: 1, Total: 15, Input: 10, Cached: 1, Output: 5,
		KnownInput: 10, KnownRequests: 1,
		UnpricedRequests: 1, UnpricedInput: 10, UnpricedCached: 1, UnpricedOutput: 5,
	}}
	if short.Since != now-3600 || !reflect.DeepEqual(short.Samples, wantShort) {
		t.Fatalf("one-hour forecast since %d: %+v", short.Since, short.Samples)
	}
	if len(short.Cycles) != activeCycles+1 || short.Cycles[activeCycles].AccountUID != "new" {
		t.Fatalf("expected all %d currently active cycles, got %d", activeCycles+1, len(short.Cycles))
	}
	cycle := short.Cycles[0]
	if cycle.AccountUID != "a000" || cycle.Model != "glm" || cycle.StartedAt != now-60 || cycle.EndsAt != now+60 ||
		cycle.ResetAt != now+60 || cycle.TotalTokens != 300 || cycle.LimitCount != 1 {
		t.Fatalf("first active cycle: %+v", cycle)
	}
	wantLong := []ForecastSample{wantShort[0], {
		Model: "glm", Requests: 13, Total: 552, Input: 206, Cached: 70, Output: 76,
		KnownInput: 164, KnownRequests: 8,
		PaidRequests: 3, PaidInput: 55, PaidCached: 10, PaidOutput: 17, PaidCredits: 9.5,
		UnpricedRequests: 3, UnpricedInput: 89, UnpricedCached: 50, UnpricedOutput: 31,
		MissingRequests: 4, Credits: 62,
		ActualTokens: 72, ActualCredits: 9.5, ActualRequests: 3,
	}, wantShort[2]}
	for _, hours := range []int{6, 24} {
		data := query(hours)
		if data.Since != oldest || !reflect.DeepEqual(data.Samples, wantLong) {
			t.Fatalf("%d-hour forecast since %d: %+v", hours, data.Since, data.Samples)
		}
	}

	if err := store.RecordCompletion(Snapshot{LastRequestUnix: now}, RequestRecord{
		AccountUID: "cycle-writer", Model: "glm", Status: 200, CreatedAt: now, InputTokens: 17, OutputTokens: 8,
	}); err != nil {
		t.Fatal(err)
	}
	cycles := query(1).Cycles
	if len(cycles) != activeCycles+2 {
		t.Fatalf("expected one additional active cycle, got %d total", len(cycles))
	}
	written := cycles[len(cycles)-1]
	if written.AccountUID != "cycle-writer" || written.Requests != 1 || written.TotalTokens != 25 {
		t.Fatalf("active cycle should derive missing total: %+v", written)
	}
}

func TestForecastSampleAddPreservesModel(t *testing.T) {
	sample := ForecastSample{
		Model: "glm", Requests: 7, Total: 100, Input: 75, Cached: 20, Output: 25,
		KnownInput: 50, KnownRequests: 5,
		PaidRequests: 2, PaidInput: 30, PaidCached: 10, PaidOutput: 10, PaidCredits: 1.5,
		UnpricedRequests: 1, UnpricedInput: 10, UnpricedCached: 5, UnpricedOutput: 5,
		MissingRequests: 2, Credits: 3.25,
		ActualTokens: 80, ActualCredits: 2.5, ActualRequests: 3,
	}
	alias := sample
	alias.Model = "glm-alias"
	sample.Add(alias)
	want := ForecastSample{
		Model: "glm", Requests: 14, Total: 200, Input: 150, Cached: 40, Output: 50,
		KnownInput: 100, KnownRequests: 10,
		PaidRequests: 4, PaidInput: 60, PaidCached: 20, PaidOutput: 20, PaidCredits: 3,
		UnpricedRequests: 2, UnpricedInput: 20, UnpricedCached: 10, UnpricedOutput: 10,
		MissingRequests: 4, Credits: 6.5,
		ActualTokens: 160, ActualCredits: 5, ActualRequests: 6,
	}
	if sample != want {
		t.Fatalf("merged forecast sample = %+v, want %+v", sample, want)
	}
}

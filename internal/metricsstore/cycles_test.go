package metricsstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type cycleTestStore interface {
	RecordCompletion(Snapshot, RequestRecord) error
	ReconcileRequestCredit(string, float64) error
	RecordModelLimit(string, string, int64, int64) error
	QueryModelCycles(context.Context, CycleFilter) (CyclePage, error)
}

func TestModelCycles(t *testing.T) {
	retention := Retention{MaxAge: 90 * 24 * time.Hour}
	t.Run("SQLite", func(t *testing.T) {
		store, err := Open(filepath.Join(t.TempDir(), "metrics.db"), retention)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		testModelCycles(t, store)
	})
	t.Run("Postgres", func(t *testing.T) {
		store := openCycleTestPostgres(t)
		store.SetRetention(retention)
		testModelCycles(t, store)
	})
}

func openCycleTestPostgres(t testing.TB) *PostgresStore {
	t.Helper()
	dsn := os.Getenv("WB_CYCLES_TEST_DSN")
	if dsn == "" {
		t.Skip("WB_CYCLES_TEST_DSN must point to a disposable PostgreSQL database")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("could not open the disposable PostgreSQL database")
	}
	t.Cleanup(func() { db.Close() })

	schema := "wb_cycles_test_" + strings.ToLower(rand.Text())
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("could not create a test schema in the disposable PostgreSQL database")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("could not clean up PostgreSQL test schema %s", schema)
		}
	})

	schemaDSN := dsn + " search_path=" + schema
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		uri, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("invalid disposable PostgreSQL URL")
		}
		query := uri.Query()
		query.Set("search_path", schema)
		uri.RawQuery = query.Encode()
		schemaDSN = uri.String()
	}
	store, err := OpenPostgres(schemaDSN, 4, 2, 0, 0)
	if err != nil {
		t.Fatal("could not initialize the PostgreSQL test schema")
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func testModelCycles(t *testing.T, store cycleTestStore) {
	const (
		day      = 24 * 60 * 60
		accountA = "account-a"
		accountB = "account-b"
		deepseek = "deepseek-v4-pro"
		glm      = "glm-5.2"
	)
	now := time.Now().Unix()
	started := now - 6*60*60
	reset := started + 2*60*60
	firstLimit, lastLimit := started+30, started+31
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	query := func(filter CycleFilter) CyclePage {
		t.Helper()
		page, err := store.QueryModelCycles(ctx, filter)
		if err != nil {
			t.Fatalf("query cycles with %+v: %v", filter, err)
		}
		return page
	}
	getCurrent := func(uid, model string, at int64) ModelCycle {
		t.Helper()
		page := query(CycleFilter{View: "current", AccountUID: uid, Model: model, Now: at})
		if page.Total != 1 || len(page.Items) != 1 {
			t.Fatalf("current cycle for %s/%s: %+v", uid, model, page)
		}
		cycle := page.Items[0]
		if cycle.AccountUID != uid || cycle.Model != model {
			t.Fatalf("current filter for %s/%s returned %+v", uid, model, cycle)
		}
		return cycle
	}
	record := func(id, uid, model, source string, completedAt int64, status int, credit float64, errorCode string) {
		t.Helper()
		request := RequestRecord{
			ID: id, AccountUID: uid, Model: model, CreditSource: source, CreditsConsumed: credit,
			CreatedAt: completedAt - 10, Status: status, ErrorCode: errorCode,
			InputTokens: 80, OutputTokens: 20, TotalTokens: 100, CacheReadTokens: 40,
		}
		delta := Snapshot{
			Requests: 1, InputTokens: request.InputTokens, OutputTokens: request.OutputTokens,
			TotalTokens: request.TotalTokens, CacheRead: request.CacheReadTokens,
			LastRequestUnix: completedAt, CreditsConsumed: credit,
		}
		if status >= 200 && status < 300 {
			delta.Successes = 1
		} else {
			delta.Failures = 1
		}
		switch source {
		case "upstream":
			delta.CreditsUpstream, delta.CreditRequests = credit, 1
		case "estimated":
			delta.CreditsEstimated, delta.CreditRequests = credit, 1
		}
		if err := store.RecordCompletion(delta, request); err != nil {
			t.Fatalf("record completion %s: %v", id, err)
		}
	}
	limit := func(uid, model string, observedAt, resetAt int64) {
		t.Helper()
		if err := store.RecordModelLimit(uid, model, observedAt, resetAt); err != nil {
			t.Fatalf("record limit %s/%s at %d: %v", uid, model, observedAt, err)
		}
	}

	record("estimated", accountA, deepseek, "estimated", started, 200, .75, "")
	record("unknown", accountA, deepseek, "unknown", started+1, 201, 0, "")
	record("other-model", accountA, glm, "upstream", started+2, 200, 1, "")
	record("other-account", accountB, deepseek, "upstream", started+3, 200, 2.5, "")
	record("workbuddy-failure", accountA, deepseek, "upstream", started+4, 502, 8, "6005")
	record("codearts", accountA, "codearts/"+deepseek, "upstream", started+5, 200, 8, "")
	record("raccoon", accountA, "raccoon/"+deepseek, "upstream", started+6, 200, 8, "")

	initial := getCurrent(accountA, deepseek, started+10)
	if initial.StartedAt != started || initial.EndsAt != started+day || initial.LimitCount != 0 {
		t.Fatalf("initial window must start at completion and run 24 hours: %+v", initial)
	}
	assertCycleUsage(t, initial, 2, 1, 0, .75)
	assertCycleUsage(t, getCurrent(accountA, glm, started+10), 1, 0, 1, 0)
	assertCycleUsage(t, getCurrent(accountB, deepseek, started+10), 1, 0, 2.5, 0)

	seen := make(map[[2]string]bool)
	for number := 1; number <= 4; number++ {
		page := query(CycleFilter{View: "current", Page: number, PageSize: 1, Now: started + 10})
		if page.Total != 3 || len(page.Models) != 2 || !slices.Contains(page.Models, deepseek) || !slices.Contains(page.Models, glm) {
			t.Fatalf("current page %d has incorrect total or models: %+v", number, page)
		}
		if number == 4 {
			if len(page.Items) != 0 {
				t.Fatalf("out-of-range page has rows: %+v", page)
			}
			break
		}
		if len(page.Items) != 1 {
			t.Fatalf("current page %d has incorrect size: %+v", number, page)
		}
		key := [2]string{page.Items[0].AccountUID, page.Items[0].Model}
		if seen[key] {
			t.Fatalf("duplicate row across current pages: %v", key)
		}
		seen[key] = true
	}
	for _, key := range [][2]string{{accountA, deepseek}, {accountA, glm}, {accountB, deepseek}} {
		if !seen[key] {
			t.Fatalf("missing row across current pages: %v", key)
		}
	}

	limit(accountA, deepseek, firstLimit, reset)
	limit(accountA, deepseek, firstLimit, reset)
	limit(accountA, deepseek, lastLimit, 0)
	current := getCurrent(accountA, deepseek, lastLimit+1)
	if current.StartedAt != started || current.EndsAt != reset || current.ResetAt != reset || current.LimitCount != 3 ||
		current.FirstLimitAt != firstLimit || current.LastLimitAt != lastLimit {
		t.Fatalf("limit did not update the cycle or count attempts within the same second: %+v", current)
	}
	for _, cycle := range []ModelCycle{getCurrent(accountA, glm, now), getCurrent(accountB, deepseek, now)} {
		if cycle.EndsAt != cycle.StartedAt+day || cycle.LimitCount != 0 {
			t.Fatalf("limit changed a cycle for a different account or model: %+v", cycle)
		}
	}

	limitsFilter := CycleFilter{View: "limits", AccountUID: accountA, Model: deepseek, Now: now}
	before := query(limitsFilter)
	firstFilter := limitsFilter
	firstFilter.FirstOnly = true
	if first := query(firstFilter); first.Total != 1 || len(first.Items) != 1 || first.Items[0].LimitCount != 1 || first.Items[0].ObservedAt != firstLimit {
		t.Fatalf("first per cycle: %+v", first)
	}
	if before.Total != 3 || len(before.Items) != 3 {
		t.Fatalf("expected all three limit observations: %+v", before)
	}
	observed := make(map[int64]int)
	for _, event := range before.Items {
		wantReset := reset
		if event.ObservedAt == lastLimit {
			wantReset = 0
		}
		if event.AccountUID != accountA || event.Model != deepseek || event.ResetAt != wantReset {
			t.Fatalf("limit query returned an unrelated or incomplete event: %+v", event)
		}
		assertCycleUsage(t, event, 2, 1, 0, .75)
		observed[event.ObservedAt]++
	}
	if observed[firstLimit] != 2 || observed[lastLimit] != 1 {
		t.Fatalf("unexpected limit observation times: %v", observed)
	}

	record("before-reset", accountA, deepseek, "upstream", reset-1, 200, .5, "")
	record("at-reset", accountA, deepseek, "upstream", reset, 200, 4, "")
	for _, reconciliation := range []struct {
		id     string
		credit float64
	}{{"estimated", 1.25}, {"unknown", .25}, {"unknown", .25}} {
		if err := store.ReconcileRequestCredit(reconciliation.id, reconciliation.credit); err != nil {
			t.Fatalf("reconcile %s: %v", reconciliation.id, err)
		}
	}

	current = getCurrent(accountA, deepseek, now)
	if current.StartedAt != reset || current.EndsAt != reset+day || current.LimitCount != 0 {
		t.Fatalf("completion on reset boundary did not start a new cycle: %+v", current)
	}
	assertCycleUsage(t, current, 1, 0, 4, 0)
	history := query(CycleFilter{View: "history", AccountUID: accountA, Model: deepseek, Now: now})
	if history.Total != 1 || len(history.Items) != 1 || history.Items[0].StartedAt != started || history.Items[0].EndsAt != reset {
		t.Fatalf("expected the completed cycle in history: %+v", history)
	}
	assertCycleUsage(t, history.Items[0], 3, 0, 2, 0)
	after := query(limitsFilter)
	if after.Total != before.Total || !slices.Equal(after.Items, before.Items) {
		t.Fatalf("later completions or credit reconciliation changed the limit snapshots: before=%+v after=%+v", before, after)
	}

	const limitOnly = "limit-only"
	record("limit-only", limitOnly, glm, "unknown", now-60, 429, 0, "6004")
	limit(limitOnly, glm, now-60, 0)
	limits := query(CycleFilter{View: "limits", AccountUID: limitOnly, Model: glm, Now: now})
	if limits.Total != 1 || len(limits.Items) != 1 || limits.Items[0].ObservedAt != now-60 || limits.Items[0].ResetAt != 0 {
		t.Fatalf("limit without a preceding success or known reset was lost: %+v", limits)
	}
	assertCycleUsage(t, limits.Items[0], 0, 0, 0, 0)

	fallbackEnd := started + 3 + day
	previous := query(CycleFilter{View: "history", AccountUID: accountB, Model: deepseek, Now: fallbackEnd})
	if previous.Total != 1 || len(previous.Items) != 1 || previous.Items[0].EndsAt != fallbackEnd {
		t.Fatalf("cycle without a reset did not end at the provisional 24-hour boundary: %+v", previous)
	}
	assertCycleUsage(t, previous.Items[0], 1, 0, 2.5, 0)
}

func assertCycleUsage(t *testing.T, row ModelCycle, requests, unknown int64, upstream, estimated float64) {
	t.Helper()
	if row.Requests != requests || row.TotalTokens != requests*100 || row.CacheReadTokens != requests*40 || row.OutputTokens != requests*20 ||
		row.UnknownRequests != unknown || row.CreditsUpstream != upstream || row.CreditsEstimated != estimated {
		t.Fatalf("incorrect cycle usage: %+v, want requests=%d unknown=%d upstream=%g estimated=%g", row, requests, unknown, upstream, estimated)
	}
}

// Compare exactly the same transaction and request insert with and without
// aggregation. Run only against a disposable database, like TestModelCycles.
func BenchmarkModelCycleCompletion(b *testing.B) {
	s := openCycleTestPostgres(b)
	now := time.Now().Unix()
	r := RequestRecord{AccountUID: "test", Model: "glm", Status: 200, TotalTokens: 123456, CacheReadTokens: 100000, CreditSource: "upstream", CreditsConsumed: 1.25, CreatedAt: now}
	d := Snapshot{Requests: 1, Successes: 1, LastRequestUnix: now}
	for _, enabled := range []bool{false, true} {
		name := "log-only"
		if enabled {
			name = "with-cycle"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				tx, err := s.db.Begin()
				if err != nil {
					b.Fatal(err)
				}
				var args []any
				if enabled {
					args = cycleArgs(r, now)
				}
				if err = addDeltaPostgres(tx, d); err == nil {
					err = insertRequestPostgres(tx, r, args, 1, Retention{})
				}
				if err != nil {
					tx.Rollback()
					b.Fatal(err)
				}
				if err = tx.Commit(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestCyclePersistenceAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cycles.db")
	s, err := Open(path, Retention{MaxRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	now := time.Now().Unix()
	r := RequestRecord{AccountUID: "a", Model: "m", Status: 200, CreatedAt: now, TotalTokens: 20, CreditSource: "upstream"}
	d := Snapshot{LastRequestUnix: now}
	if _, err = s.db.Exec("CREATE TRIGGER fail_cycle_log BEFORE INSERT ON request_logs BEGIN SELECT RAISE(ABORT, 'abort'); END"); err != nil {
		t.Fatal(err)
	}
	if s.RecordCompletion(d, r) == nil {
		t.Fatal("expected aborted insert")
	}
	if _, err = s.db.Exec("DROP TRIGGER fail_cycle_log"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if err = s.RecordCompletion(d, r); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.RecordModelLimit("a", "m", now+1, now+60); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	logs, err := s.RecentRequests(100)
	if err != nil || len(logs) != 1 {
		t.Fatalf("expected one retained log: %v %d", err, len(logs))
	}
	for _, view := range []string{"limits", "current"} {
		p, err := s.QueryModelCycles(context.Background(), CycleFilter{Now: now + 2, View: view})
		if err != nil || len(p.Items) != 1 || p.Items[0].Requests != 100 || p.Items[0].TotalTokens != 2000 {
			t.Fatalf("%v %+v", err, p)
		}
	}
}

func TestCycleDispatchAttribution(t *testing.T) {
	now := time.Now().Unix()
	for _, tc := range []struct{ dispatch, want int64 }{
		{now - 10, now - 10}, {0, now}, {now + 1, now}, {now - 21, now},
	} {
		r := RequestRecord{Status: 200, AccountUID: "a", Model: "glm", CreatedAt: now - 20, DispatchedAt: tc.dispatch}
		if got := cycleArgs(r, now)[2]; got != tc.want {
			t.Fatalf("dispatch %d: cycle assigned to %v, want %d", tc.dispatch, got, tc.want)
		}
	}
}

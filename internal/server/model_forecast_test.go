package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/metricsstore"
	"workbuddy2api/internal/pool"
)

type forecastTestMetrics struct {
	modelLimitTestMetrics
	settings []metricsstore.ForecastSetting
}

func (s *forecastTestMetrics) QueryForecast(_ context.Context, now int64, hours int) (metricsstore.ForecastData, error) {
	return metricsstore.ForecastData{Since: now - int64(hours)*3600, Settings: s.settings}, nil
}

func (s *forecastTestMetrics) SaveForecast(_ context.Context, v metricsstore.ForecastSetting) error {
	s.settings = []metricsstore.ForecastSetting{v}
	return nil
}

func TestModelForecastAdmin(t *testing.T) {
	s := new(forecastTestMetrics)
	h := newTestHandler(t, Config{APIKey: "test-secret", MetricsStore: s, Pool: testPoolWith(&auth.Auth{UID: "account-private"})})
	call := func(method, query, body string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/admin/model-forecast"+query, strings.NewReader(body))
		if code != 401 {
			r.Header.Set("Authorization", "Bearer test-secret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code || code == 200 && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: got %d", query, w.Code)
		}
		return w.Body.String()
	}
	call("GET", "", "", 401)
	call("PUT", "", "", 401)
	call("GET", "?hours=0", "", 400)
	for _, invalid := range []string{
		`{"model":"x"}`, `{"model":"x","daily_tokens":-1}`, `{"model":"x","daily_tokens":1.1}`,
		`{"model":"x","daily_tokens":1,"rates":[1,2]}`, `{"model":"x","daily_tokens":1,"rates":[1,null,2]}`,
		`{"model":"codearts/x","daily_tokens":1}`, `{"model":"raccoon/x","daily_tokens":1}`,
		`{"model":"x","daily_tokens":0}{}`, `{"model":"x","daily_tokens":0,"other":1}`,
	} {
		call("PUT", "", invalid, 400)
	}
	if len(s.settings) != 0 {
		t.Fatal("invalid settings persisted")
	}
	call("PUT", "", `{"model":"kimi-k3-1","daily_tokens":999,"rates":[10,0,20]}`, 200)
	body := call("GET", "", "", 200)
	if strings.Contains(body, "account-private") {
		t.Fatal("exposed UID")
	}
	var res forecastView
	if err := json.Unmarshal([]byte(body), &res); err != nil || res.Now-res.Since != 86400 || res.Credits != 1000 {
		t.Fatal(err, res)
	}
	for _, m := range res.Models {
		if m.Model == "kimi-k3" && m.DailyTokens == 999 && len(m.Rates) == 3 {
			return
		}
	}
	t.Fatal("missing normalized model settings")
}

func TestModelForecastBoundaries(t *testing.T) {
	const now = 10000
	reserve := 15.0
	accounts := []pool.Status{
		{UID: "a", CreditUpdatedAt: now, EffectiveCredits: 100, Scheduling: accountpolicy.Scheduling{ReserveCredits: &reserve}},
		{UID: "b", CreditUpdatedAt: now, EffectiveCredits: 80, Scheduling: accountpolicy.Scheduling{DisabledModels: []string{"cold"}}, ModelCooldowns: map[string]pool.ModelCooldownStatus{"hot": {Until: time.Unix(now+40, 0)}}},
		{UID: "c", CreditUpdatedAt: now, EffectiveCredits: 15, UnknownCharges: 1},
		{UID: "d", CreditUpdatedAt: now, EffectiveCredits: 80, Disabled: true},
		{UID: "e", CreditUpdatedAt: now, EffectiveCredits: 80, Cooling: true},
		{UID: "f", CreditUpdatedAt: 1, EffectiveCredits: 20, ModelCooldowns: map[string]pool.ModelCooldownStatus{"hot": observedForecastCooldown(now + 5)}},
		{UID: "g", CreditUpdatedAt: now, EffectiveCredits: 10, ModelCooldowns: map[string]pool.ModelCooldownStatus{"hot": {Until: time.Unix(now, 200_000_000)}}},
	}
	catalog := map[string]json.RawMessage{
		"a": json.RawMessage(`[{"ID":"hot"},{"ID":"cold"},{"ID":"raccoon/x"}]`),
		"b": json.RawMessage(`[{"ID":"hot"},{"ID":"cold"}]`),
		"c": json.RawMessage(`[{"ID":"hot"}]`),
		"f": json.RawMessage(`[{"ID":"hot"}]`),
		"g": json.RawMessage(`[{"ID":"hot"}]`),
	}
	data := metricsstore.ForecastData{
		Cycles: []metricsstore.ModelCycle{
			{AccountUID: "a", Model: "hot", TotalTokens: 25, EndsAt: now + 50},
			{AccountUID: "a", Model: "hot", TotalTokens: 20, EndsAt: now},
			{AccountUID: "b", Model: "hot", EndsAt: now + 20, ResetAt: now + 20},
		},
		Samples: []metricsstore.ForecastSample{{Model: "hot", Total: 222}, {Model: "codearts/x", Total: 5}},
	}
	view := buildForecast(now, accounts, catalog, data)
	if view.Credits != 195 || view.Known != 4 || view.Unknown != 1 || view.Stale != 1 || len(view.Models) != 2 {
		t.Fatal(view)
	}
	hot, cold := view.Models[0], view.Models[1]
	if hot.Model != "hot" || hot.Limited != 3 || hot.ResetAt != now+5 || hot.Unknown != 1 || hot.Stale != 1 || hot.RetryOnly != 1 || hot.RetryAt != now+1 {
		t.Fatalf("hot counts: %+v", hot)
	}
	if len(hot.Accounts) != 1 || hot.Accounts[0] != (forecastAccount{CycleSource: "observed", Used: 25, Credits: 85, EndsAt: now + 50}) {
		t.Fatalf("hot available: %+v", hot.Accounts)
	}
	if len(hot.Recovering) != 2 || hot.Recovering[0] != (forecastAccount{CycleSource: "upstream", Credits: 80, EndsAt: now + 20, AvailableAt: now + 40}) || hot.Recovering[1] != (forecastAccount{CycleSource: "upstream", Credits: 20, EndsAt: now + 5, AvailableAt: now + 5}) {
		t.Fatalf("hot recovering: %+v", hot.Recovering)
	}
	if cold.Model != "cold" || cold.DailyTokens != 0 || len(cold.Accounts) != 1 || cold.Accounts[0].Credits != 85 {
		t.Fatal(cold)
	}
}

func observedForecastCooldown(at int64) pool.ModelCooldownStatus {
	until := time.Unix(at, 0).UTC()
	return pool.ModelCooldownStatus{Until: until, Reason: "429 rate limit code=6004; reset_at=" + until.Format(time.RFC3339)}
}

func TestModelForecastAccountRecovery(t *testing.T) {
	const now = 10000
	const model = "hot"
	catalog := map[string]json.RawMessage{"a": json.RawMessage(`[{"ID":"hot"}]`)}
	reset := observedForecastCooldown(now + 60)
	reserve := 10.0
	account := pool.Status{
		UID: "a", CreditUpdatedAt: now, EffectiveCredits: 100,
		Scheduling: accountpolicy.Scheduling{ReserveCredits: &reserve},
		Cooling:    true, CoolKind: pool.CoolRateLimit.String(), Until: reset.Until, Reason: reset.Reason,
	}
	for _, tc := range []struct {
		name               string
		modelReset, retry  int64
		wantEnd, wantReady int64
	}{
		{"account only preserves partial daily usage", 0, 0, 120, 60},
		{"account after model", 30, 0, 30, 60},
		{"model after account", 90, 0, 90, 90},
		{"model retry after both", 30, 100, 30, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := account
			c := metricsstore.ModelCycle{Model: model, AccountUID: st.UID, EndsAt: now + 120, TotalTokens: 75}
			if tc.modelReset > 0 {
				c.ResetAt = now + tc.modelReset
				c.EndsAt = c.ResetAt
			}
			if tc.retry > 0 {
				st.ModelCooldowns = map[string]pool.ModelCooldownStatus{model: {Until: time.Unix(now+tc.retry, 0)}}
			}
			v := buildForecast(now, []pool.Status{st}, catalog, metricsstore.ForecastData{Cycles: []metricsstore.ModelCycle{c}})
			m := v.Models[0]
			want := forecastAccount{CycleSource: "observed", Credits: 90, Used: 75, EndsAt: now + tc.wantEnd, AvailableAt: now + tc.wantReady}
			if tc.modelReset > 0 {
				want.CycleSource = "upstream"
			}
			if v.Known != 0 || v.Credits != 0 || len(m.Accounts) != 0 || m.Limited != 1 || m.ResetAt != want.AvailableAt ||
				len(m.Recovering) != 1 || m.Recovering[0] != want {
				t.Fatalf("unexpected recovery: %+v, pool credits %v", m, v.Credits)
			}
		})
	}

	data := metricsstore.ForecastData{Samples: []metricsstore.ForecastSample{{Model: model, Total: 1}}}
	m := buildForecast(now, []pool.Status{account}, nil, data).Models[0]
	if m.Unverified != 1 || len(m.Recovering) != 0 {
		t.Fatalf("account recovery does not grant model access: %+v", m)
	}
	retry := account
	retry.ModelCooldowns = map[string]pool.ModelCooldownStatus{model: {Until: time.Unix(now+15, 0)}}
	m = buildForecast(now, []pool.Status{retry}, catalog, data).Models[0]
	if m.RetryOnly != 1 || m.RetryAt != now+60 || len(m.Recovering) != 0 || len(m.Accounts) != 0 {
		t.Fatalf("retry deadline treated as recovery: %+v", m)
	}
	for name, change := range map[string]func(*pool.Status){
		"fallback":  func(s *pool.Status) { s.Reason = "429 rate limit code=6004; reset time unavailable" },
		"mismatch":  func(s *pool.Status) { s.Until = s.Until.Add(time.Second) },
		"soft":      func(s *pool.Status) { s.CoolKind = pool.CoolSoft.String() },
		"exhausted": func(s *pool.Status) { s.CoolKind = pool.CoolHard.String() },
		"auth":      func(s *pool.Status) { s.AuthUntil = time.Unix(now, 500) },
		"breaker":   func(s *pool.Status) { s.BreakerUntil = time.Unix(now+1, 0) },
		"disabled":  func(s *pool.Status) { s.Disabled = true },
		"reserve":   func(s *pool.Status) { s.EffectiveCredits = reserve },
		"unknown":   func(s *pool.Status) { s.UnknownCharges = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			st := account
			change(&st)
			m := buildForecast(now, []pool.Status{st}, catalog, data).Models[0]
			if len(m.Accounts)+len(m.Recovering) != 0 {
				t.Fatalf("unexpected capacity: %+v", m)
			}
		})
	}
}

func TestModelForecastAccountEligibility(t *testing.T) {
	const now = 10000
	const model = "kimi-k3"
	reserve := 50.0
	credit := func(uid string, points float64) pool.Status {
		return pool.Status{UID: uid, CreditUpdatedAt: now, EffectiveCredits: points}
	}
	cases := []struct {
		name        string
		account     pool.Status
		catalog     string
		cycle       metricsstore.ModelCycle
		poolKnown   int
		poolUnknown int
		credits     float64
		available   int
		unknown     int
		unverified  int
		exhausted   int
	}{
		{name: "disabled", account: pool.Status{UID: "a", Disabled: true}},
		{name: "pending group", account: pool.Status{UID: "a", PendingGroups: []string{"g"}}},
		{name: "deleting", account: pool.Status{UID: "a", Deleting: true}},
		{name: "unattached shared credential", account: pool.Status{UID: "a", Unattached: true, CreditUpdatedAt: now, EffectiveCredits: 50}},
		{name: "auth isolated", account: pool.Status{UID: "a", AuthUntil: time.Unix(now+50, 0)}},
		{name: "breaker open", account: pool.Status{UID: "a", BreakerUntil: time.Unix(now+50, 0)}},
		{name: "charging unknown", account: pool.Status{UID: "a", CreditUpdatedAt: now, UnknownCharges: 1, EffectiveCredits: 50}, poolUnknown: 1, unknown: 1},
		{name: "no balance reading", account: pool.Status{UID: "a"}, poolUnknown: 1, unknown: 1},
		{name: "invalid balance", account: credit("a", math.NaN()), poolUnknown: 1, unknown: 1},
		{name: "zero balance", account: credit("a", 0), poolKnown: 1, exhausted: 1},
		{name: "reserve covers balance", account: pool.Status{UID: "a", CreditUpdatedAt: now, EffectiveCredits: 50, Scheduling: accountpolicy.Scheduling{ReserveCredits: &reserve}}, poolKnown: 1, exhausted: 1},
		{name: "model blocked by alias", account: pool.Status{UID: "a", CreditUpdatedAt: now, EffectiveCredits: 50, Scheduling: accountpolicy.Scheduling{DisabledModels: []string{"kimi-k3-1"}}}, poolKnown: 1, credits: 50},
		{name: "known empty catalog", account: credit("a", 50), catalog: `[]`, cycle: metricsstore.ModelCycle{EndsAt: now + 50, TotalTokens: 10}, poolKnown: 1, credits: 50},
		{name: "known catalog lacks model", account: credit("a", 50), catalog: `[{"ID":"other"}]`, cycle: metricsstore.ModelCycle{EndsAt: now + 50, TotalTokens: 10}, poolKnown: 1, credits: 50},
		{name: "uncollected catalog", account: credit("a", 50), catalog: `null`, poolKnown: 1, credits: 50, unverified: 1},
		{name: "uncollected catalog with usage", account: credit("a", 50), catalog: `null`, cycle: metricsstore.ModelCycle{EndsAt: now + 50, TotalTokens: 10}, poolKnown: 1, credits: 50, available: 1},
		{name: "uncollected catalog with expired usage cycle", account: credit("a", 50), catalog: `null`, cycle: metricsstore.ModelCycle{EndsAt: now, TotalTokens: 10}, poolKnown: 1, credits: 50, unverified: 1},
		{name: "catalog alias and missing cycle", account: credit("a", 50), poolKnown: 1, credits: 50, available: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.catalog
			if raw == "" {
				raw = `[{"ID":"kimi-k3-1"}]`
			}
			cycle := tc.cycle
			cycle.AccountUID, cycle.Model = tc.account.UID, "kimi-k3-1"
			data := metricsstore.ForecastData{Cycles: []metricsstore.ModelCycle{cycle}, Samples: []metricsstore.ForecastSample{{Model: model, Total: 10}}}
			view := buildForecast(now, []pool.Status{tc.account}, map[string]json.RawMessage{"a": json.RawMessage(raw)}, data)
			if view.Known != tc.poolKnown || view.Unknown != tc.poolUnknown || view.Credits != tc.credits {
				t.Fatalf("pool counts: %+v", view)
			}
			m := view.Models[0]
			if m.Model != model || m.Unknown != tc.unknown || m.Unverified != tc.unverified || m.Exhausted != tc.exhausted || len(m.Accounts) != tc.available || len(m.Recovering) != 0 {
				t.Fatalf("model counts: %+v", m)
			}
			source := "unknown"
			if cycle.EndsAt > now {
				source = "observed"
			}
			if tc.available > 0 && m.Accounts[0] != (forecastAccount{CycleSource: source, Credits: tc.credits, Used: cycle.TotalTokens, EndsAt: cycle.EndsAt}) {
				t.Fatalf("available account: %+v", m.Accounts)
			}
		})
	}
}

func TestModelForecastMergeAliasCooldowns(t *testing.T) {
	const now = 10000
	st := pool.Status{UID: "a", CreditUpdatedAt: now, EffectiveCredits: 50, ModelCooldowns: map[string]pool.ModelCooldownStatus{
		"kimi-k3":   {Until: time.Unix(now+90, 0), Reason: "429 rate limit code=6004; reset time unavailable; model=kimi-k3"},
		"kimi-k3-1": observedForecastCooldown(now + 80),
	}}
	data := metricsstore.ForecastData{Cycles: []metricsstore.ModelCycle{
		{AccountUID: "a", Model: "kimi-k3-1", EndsAt: now + 800, TotalTokens: 20},
		{AccountUID: "a", Model: "kimi-k3", EndsAt: now + 900, TotalTokens: 30},
	}}
	m := buildForecast(now, []pool.Status{st}, nil, data).Models[0]
	if m.Model != "kimi-k3" || m.ResetAt != now+90 || m.RetryAt != 0 || m.Limited != 1 || len(m.Recovering) != 1 || m.Recovering[0] != (forecastAccount{CycleSource: "upstream", Credits: 50, Used: 50, EndsAt: now + 80, AvailableAt: now + 90}) {
		t.Fatalf("merged cooldown: %+v", m)
	}
}

func TestForecastUsageSources(t *testing.T) {
	const now int64 = 10*86400 + 3600
	const day = 86400
	const oldest = now - day
	empty := metricsstore.ModelCycle{}
	partial := metricsstore.ModelCycle{TotalTokens: 15, EndsAt: now + 60}
	observed := metricsstore.ForecastHistory{FirstAt: now - 100, Tokens24: 50, TokensToday: 30}
	reset := observed
	reset.LastReset, reset.AfterResetFirst, reset.AfterResetTokens = now-90, now-45, 20
	missing := reset
	missing.IncompleteAfterReset, missing.Incomplete24, missing.IncompleteToday = true, true, true
	for _, tc := range []struct {
		name            string
		earliest        int64
		c               metricsstore.ModelCycle
		h               metricsstore.ForecastHistory
		source          string
		used, end       int64
		has24, hasToday bool
	}{
		{"no logs", 0, empty, metricsstore.ForecastHistory{}, "unknown", 0, 0, false, false},
		{"partial retention", now - 300, empty, observed, "reconstructed", 50, now - 100 + day, false, false},
		{"idle with coverage", oldest, empty, metricsstore.ForecastHistory{}, "unused", 0, 0, true, true},
		{"provisional differs from trailing", oldest, partial, observed, "observed", 15, now + 60, true, true},
		{"first use after reset", oldest, partial, reset, "anchored", 20, now - 45 + day, true, true},
		{"anchor intact though day truncated", now - 90, partial, reset, "anchored", 20, now - 45 + day, false, false},
		{"anchor truncated", now - 80, partial, reset, "observed", 15, now + 60, false, false},
		{"missing token counts", oldest, partial, missing, "observed", 15, now + 60, false, false},
		{"idle after reset", oldest, empty, metricsstore.ForecastHistory{LastReset: now - 5, FirstAt: now - 100, Tokens24: 16}, "unused", 0, 0, true, true},
		{"current rejection wins", oldest, metricsstore.ModelCycle{EndsAt: now + 200, ResetAt: now + 200}, reset, "upstream", 0, now + 200, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := forecastUsage(now, tc.earliest, tc.c, tc.h)
			if a.CycleSource != tc.source || a.Used != tc.used || a.EndsAt != tc.end ||
				(a.History24 != nil) != tc.has24 || (a.HistoryToday != nil) != tc.hasToday ||
				tc.has24 && *a.History24 != tc.h.Tokens24 || tc.hasToday && *a.HistoryToday != tc.h.TokensToday {
				t.Fatalf("usage = %+v", a)
			}
		})
	}
}

func TestForecastHistoryIgnoresBalanceAndMergesAliases(t *testing.T) {
	const now = 1000000
	data := metricsstore.ForecastData{Earliest: now - 86400, Limits: []metricsstore.ModelCycle{
		{Model: "kimi-k3", AccountUID: "low-private", TotalTokens: 120},
		{Model: "kimi-k3-1", AccountUID: "zero-private", TotalTokens: 100},
	}}
	catalog := map[string]json.RawMessage{}
	var statuses []pool.Status
	for i, uid := range []string{"zero-private", "low-private", "high-private"} {
		catalog[uid] = json.RawMessage(`[{"ID":"kimi-k3"}]`)
		statuses = append(statuses, pool.Status{UID: uid, CreditUpdatedAt: now, EffectiveCredits: []float64{0, .1, 9000}[i], InFlight: i})
		for _, name := range []string{"kimi-k3", "kimi-k3-1"} {
			data.History = append(data.History, metricsstore.ForecastHistory{AccountUID: uid, Model: name, FirstAt: now - 50, Tokens24: 30, TokensToday: 10, LastReset: now - 30, AfterResetFirst: now - 15, AfterResetTokens: 5})
		}
	}
	view := buildForecast(now, statuses, catalog, data)
	m := view.Models[0]
	if len(view.Models) != 1 || m.DailyTokens != 0 || m.Exhausted != 1 || len(m.Accounts) != 2 || m.LimitHistory != (forecastLimitHistory{Count: 2, Min: 100, Median: 110, Max: 120}) {
		t.Fatalf("independent model settings and history: %+v", m)
	}
	for _, a := range m.Accounts {
		if a.CycleSource != "anchored" || a.Used != 10 || a.InFlight <= 0 || a.History24 == nil || *a.History24 != 60 || a.HistoryToday == nil || *a.HistoryToday != 20 {
			t.Fatalf("balance changed usage: %+v", a)
		}
	}
	if raw, err := json.Marshal(view); err != nil || strings.Contains(string(raw), "-private") {
		t.Fatal("forecast leaked account metadata or failed to serialize")
	}
}

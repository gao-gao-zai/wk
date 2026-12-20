package server

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"workbuddy2api/internal/metricsstore"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// Keep account boundaries for min(credit capacity, daily headroom). The
// calculator needs neither account identifiers nor credential metadata.
type forecastAccount struct {
	Credits     float64 `json:"credits"`
	Used        int64   `json:"used"`
	EndsAt      int64   `json:"ends_at"`
	AvailableAt int64   `json:"available_at,omitempty"`
}

type forecastModel struct {
	metricsstore.ForecastSetting
	Sample     metricsstore.ForecastSample `json:"sample"`
	Accounts   []forecastAccount           `json:"accounts"`
	Recovering []forecastAccount           `json:"recovering"`
	Unknown    int                         `json:"unknown"`
	Unverified int                         `json:"unverified"`
	Exhausted  int                         `json:"exhausted"`
	Stale      int                         `json:"stale"`
	Limited    int                         `json:"limited"`
	RetryOnly  int                         `json:"retry_only"`
	RetryAt    int64                       `json:"retry_at"`
	ResetAt    int64                       `json:"reset_at"`
}

type forecastView struct {
	Now     int64            `json:"now"`
	Since   int64            `json:"since"`
	Credits float64          `json:"credits"`
	Known   int              `json:"known"`
	Unknown int              `json:"unknown"`
	Stale   int              `json:"stale"`
	Models  []*forecastModel `json:"models"`
}

func forecastID(id string) string {
	if !metricsstore.ValidForecastModel(id) {
		return ""
	}
	return upstream.NormalizeModelID(id)
}

func (h *Handler) saveModelForecast(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Model       string     `json:"model"`
		DailyTokens *int64     `json:"daily_tokens"`
		Rates       []*float64 `json:"rates"`
	}
	invalid := func() { writeOpenAIError(w, 400, "invalid_forecast", "invalid model, daily limit or rates") }
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || forecastID(req.Model) == "" ||
		req.DailyTokens == nil || *req.DailyTokens < 0 || *req.DailyTokens > 1e15 || req.Rates != nil && len(req.Rates) != 3 {
		invalid()
		return
	}
	setting := metricsstore.ForecastSetting{Model: forecastID(req.Model), DailyTokens: *req.DailyTokens}
	for i, rate := range req.Rates {
		if rate == nil || *rate < 0 || *rate > 1e9 || (i != 1 && *rate == 0) {
			invalid()
			return
		}
		setting.Rates = append(setting.Rates, *rate)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	store, ok := h.cfg.MetricsStore.(metricsstore.ForecastStore)
	if !ok || store.SaveForecast(ctx, setting) != nil {
		writeOpenAIError(w, 503, "forecast_unavailable", "forecast settings unavailable")
		return
	}
	writeJSON(w, 200, setting)
}

func (h *Handler) modelForecast(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	hours := 6
	if q := r.URL.Query(); q.Has("hours") {
		hours, _ = strconv.Atoi(q.Get("hours"))
		if hours != 1 && hours != 6 && hours != 24 {
			writeOpenAIError(w, 400, "invalid_window", "hours must be 1, 6 or 24")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	store, ok := h.cfg.MetricsStore.(metricsstore.ForecastStore)
	if ok && h.cfg.Pool != nil {
		if view, err := h.cfg.Pool.ReadDisplay(ctx, ""); err == nil {
			now := view.SampledAt.Unix()
			if data, err := store.QueryForecast(ctx, now, hours); err == nil {
				catalog := h.workBuddyModelSnapshots(view.Accounts, nil, false)
				writeJSON(w, 200, buildForecast(now, view.Accounts, catalog, data))
				return
			}
		}
	}
	writeOpenAIError(w, 503, "forecast_unavailable", "forecast data unavailable")
}

func buildForecast(now int64, statuses []pool.Status, catalog map[string]json.RawMessage, data metricsstore.ForecastData) forecastView {
	view := forecastView{Now: now, Since: data.Since, Models: []*forecastModel{}}
	models := make(map[string]*forecastModel)
	ensure := func(id string) *forecastModel {
		if models[id] == nil {
			m := &forecastModel{Accounts: []forecastAccount{}, Recovering: []forecastAccount{}}
			m.Model = id
			models[id] = m
			view.Models = append(view.Models, m)
		}
		return models[id]
	}
	type candidate struct {
		status    *pool.Status
		models    map[string]bool // nil when no usable catalog was collected
		cooldowns map[string]forecastCooldown
	}
	accounts := make([]candidate, 0, len(statuses))
	for i := range statuses {
		st := &statuses[i]
		if st.Disabled || st.Deleting || st.Unattached || len(st.PendingGroups) != 0 ||
			st.Cooling || st.Until.Unix() > now || st.AuthUntil.Unix() > now || st.BreakerUntil.Unix() > now {
			continue
		}
		account := candidate{status: st, cooldowns: forecastCooldowns(st.ModelCooldowns, now)}
		var infos []upstream.ModelInfo
		if json.Unmarshal(catalog[st.UID], &infos) == nil && infos != nil {
			account.models = make(map[string]bool, len(infos))
			for _, info := range infos {
				if id := forecastID(info.ID); id != "" {
					account.models[id] = true
					ensure(id)
				}
			}
		}
		if account.models == nil {
			for id, cooldown := range account.cooldowns {
				if cooldown.resetAt > 0 {
					ensure(id)
				}
			}
		}
		accounts = append(accounts, account)
	}
	// Never trigger active model discovery from an admin forecast.
	if len(models) == 0 {
		for _, item := range staticModels {
			if id, ok := item["id"].(string); ok {
				ensure(id)
			}
		}
	}
	for _, setting := range data.Settings {
		if id := forecastID(setting.Model); id != "" {
			setting.Model = id
			ensure(id).ForecastSetting = setting
		}
	}
	for _, s := range data.Samples {
		id := forecastID(s.Model)
		if id == "" {
			continue
		}
		p := &ensure(id).Sample
		p.Model = id
		p.Add(s)
	}
	type key struct{ uid, model string }
	cycles := make(map[key]metricsstore.ModelCycle)
	for _, c := range data.Cycles {
		id := forecastID(c.Model)
		if id == "" || c.StartedAt > now || c.EndsAt <= now {
			continue
		}
		ensure(id)
		k := key{c.AccountUID, id}
		sum := cycles[k]
		sum.TotalTokens += c.TotalTokens
		sum.ResetAt = max(sum.ResetAt, c.ResetAt)
		if sum.EndsAt == 0 || c.EndsAt < sum.EndsAt {
			sum.EndsAt = c.EndsAt
		}
		cycles[k] = sum
	}
	for _, account := range accounts {
		st := account.status
		known := st.CreditUpdatedAt > 0 && st.UnknownCharges == 0 && st.EffectiveCredits >= 0 && !math.IsInf(st.EffectiveCredits, 0)
		points := st.EffectiveCredits
		if reserve := st.Scheduling.ReserveCredits; reserve != nil && *reserve > 0 {
			points = max(0, points-*reserve)
		}
		stale := known && now-st.CreditUpdatedAt > 1800
		if known {
			view.Known++
			view.Credits += points
			if stale {
				view.Stale++
			}
		} else {
			view.Unknown++
		}
		disabled := make(map[string]bool, len(st.Scheduling.DisabledModels))
		for _, id := range st.Scheduling.DisabledModels {
			disabled[forecastID(id)] = true
		}
		for id, m := range models {
			if disabled[id] || account.models != nil && !account.models[id] {
				continue
			}
			c := cycles[key{st.UID, id}]
			cooldown := account.cooldowns[id]
			if account.models == nil && c.EndsAt == 0 && cooldown.resetAt == 0 && cooldown.retryAt == 0 {
				if !known || points > 0 {
					m.Unverified++
				}
				continue
			}
			if !known {
				m.Unknown++
				continue
			}
			if points <= 0 {
				m.Exhausted++
				continue
			}
			result := forecastAccount{Credits: points, Used: c.TotalTokens, EndsAt: c.EndsAt}
			if reset := max(c.ResetAt, cooldown.resetAt); reset > now {
				// A persisted pool reset can outlive a failed cycle write. It
				// supersedes a provisional end; a later local retry does not.
				result.EndsAt = reset
				result.AvailableAt = max(reset, cooldown.retryAt)
				m.Limited++
				if m.ResetAt == 0 || result.AvailableAt < m.ResetAt {
					m.ResetAt = result.AvailableAt
				}
				m.Recovering = append(m.Recovering, result)
			} else if cooldown.retryAt > now {
				m.Limited++
				m.RetryOnly++
				if m.RetryAt == 0 || cooldown.retryAt < m.RetryAt {
					m.RetryAt = cooldown.retryAt
				}
				continue
			} else {
				m.Accounts = append(m.Accounts, result)
			}
			if stale {
				m.Stale++
			}
		}
	}
	sort.Slice(view.Models, func(i, j int) bool {
		a, b := view.Models[i], view.Models[j]
		if a.Sample.Total != b.Sample.Total {
			return a.Sample.Total > b.Sample.Total
		}
		return a.Model < b.Model
	})
	return view
}

type forecastCooldown struct {
	resetAt int64
	retryAt int64
}

func forecastCooldowns(statuses map[string]pool.ModelCooldownStatus, now int64) map[string]forecastCooldown {
	if len(statuses) == 0 {
		return nil
	}
	out := make(map[string]forecastCooldown, len(statuses))
	for model, st := range statuses {
		id := forecastID(model)
		until := st.Until.Unix()
		if st.Until.Nanosecond() != 0 {
			until++
		}
		if id == "" || until <= now {
			continue
		}
		c := out[id]
		// applyErrorPolicy records a parsed upstream reset in the reason. The
		// plain 429 and unparseable 6004 paths only set a local retry deadline.
		reason, _, _ := strings.Cut(st.Reason, "; model=")
		if _, reset, found := strings.Cut(reason, "; reset_at="); found {
			if deadline, err := time.Parse(time.RFC3339, reset); err == nil && deadline.Equal(st.Until) {
				c.resetAt = max(c.resetAt, until)
				out[id] = c
				continue
			}
		}
		c.retryAt = max(c.retryAt, until)
		out[id] = c
	}
	return out
}

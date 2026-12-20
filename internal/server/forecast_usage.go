package server

import (
	"slices"

	"workbuddy2api/internal/metricsstore"
)

type forecastKey struct{ uid, model string }

type forecastLimitHistory struct {
	Count  int   `json:"count"`
	Min    int64 `json:"min"`
	Median int64 `json:"median"`
	Max    int64 `json:"max"`
}

// Only verified, completed observations reach this summary. A suggested
// limit is never applied implicitly, even if all samples agree.
func forecastLimits(samples []metricsstore.ModelCycle) map[string]forecastLimitHistory {
	values := make(map[string][]int64)
	for _, c := range samples {
		if id := forecastID(c.Model); id != "" && c.TotalTokens > 0 {
			values[id] = append(values[id], c.TotalTokens)
		}
	}
	out := make(map[string]forecastLimitHistory, len(values))
	for id, v := range values {
		slices.Sort(v)
		n := len(v)
		a, b := v[(n-1)/2], v[n/2]
		out[id] = forecastLimitHistory{Count: n, Min: v[0], Max: v[n-1], Median: a + (b-a)/2}
	}
	return out
}

func forecastHistories(rows []metricsstore.ForecastHistory) map[forecastKey]metricsstore.ForecastHistory {
	out := make(map[forecastKey]metricsstore.ForecastHistory, len(rows))
	for _, h := range rows {
		id := forecastID(h.Model)
		if id == "" || h.AccountUID == "" {
			continue
		}
		key := forecastKey{h.AccountUID, id}
		if prev, ok := out[key]; ok {
			// Historical aliases share consumption. Different reset boundaries
			// cannot be joined reliably from per-name aggregates.
			h.Tokens24 += prev.Tokens24
			h.TokensToday += prev.TokensToday
			h.Incomplete24 = h.Incomplete24 || prev.Incomplete24
			h.IncompleteToday = h.IncompleteToday || prev.IncompleteToday
			if h.FirstAt == 0 || prev.FirstAt > 0 && prev.FirstAt < h.FirstAt {
				h.FirstAt = prev.FirstAt
			}
			if prev.LastReset != h.LastReset {
				h.IncompleteAfterReset = true
			}
			h.IncompleteAfterReset = h.IncompleteAfterReset || prev.IncompleteAfterReset
			h.AfterResetTokens += prev.AfterResetTokens
			if h.AfterResetFirst == 0 || prev.AfterResetFirst > 0 && prev.AfterResetFirst < h.AfterResetFirst {
				h.AfterResetFirst = prev.AfterResetFirst
			}
		}
		out[key] = h
	}
	return out
}

// A reset closes an old cycle. The next cycle starts on use, even if the
// account remained idle for hours. Neither balance nor model price enters
// this calculation. A nil historical total means unknown, never zero.
func forecastUsage(now, earliest int64, c metricsstore.ModelCycle, h metricsstore.ForecastHistory) forecastAccount {
	const day = 86400
	today := (now+8*3600)/day*day - 8*3600
	a := forecastAccount{Used: c.TotalTokens, EndsAt: c.EndsAt, CycleSource: "unknown"}
	if earliest > 0 && earliest <= now-day && !h.Incomplete24 && h.Tokens24 >= c.TotalTokens {
		a.History24 = &h.Tokens24
	}
	if earliest > 0 && earliest <= today && !h.IncompleteToday {
		a.HistoryToday = &h.TokensToday
	}
	if c.ResetAt > now {
		a.CycleSource = "upstream"
		return a
	}
	if h.LastReset > now-day && h.LastReset <= now && earliest > 0 && earliest <= h.LastReset && !h.IncompleteAfterReset {
		// The current aggregate can include a long request whose entry fell
		// outside the retained log window. Do not promote a smaller replay.
		if h.AfterResetFirst >= h.LastReset && h.AfterResetFirst <= now && h.AfterResetTokens > 0 &&
			(c.StartedAt < h.LastReset || h.AfterResetTokens >= c.TotalTokens) {
			a.Used, a.EndsAt, a.CycleSource = h.AfterResetTokens, h.AfterResetFirst+day, "anchored"
			return a
		}
		if h.AfterResetFirst == 0 && h.AfterResetTokens == 0 && c.EndsAt == 0 {
			a.CycleSource = "unused"
			return a
		}
	}
	switch {
	case c.EndsAt > now:
		a.CycleSource = "observed"
	case h.FirstAt > now-day && h.FirstAt <= now && h.Tokens24 > 0:
		// No active aggregate (e.g. before the cycle writer was installed).
		// This is a provisional start only, never a confirmed reset.
		a.Used, a.EndsAt, a.CycleSource = h.Tokens24, h.FirstAt+day, "reconstructed"
	case a.History24 != nil && h.Tokens24 == 0:
		a.CycleSource = "unused"
	}
	return a
}

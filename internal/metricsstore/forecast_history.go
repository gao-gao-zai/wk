package metricsstore

import (
	"context"
	"database/sql"
)

// ForecastHistory contains account-local usage, independent of current balances.
// FirstAt is the first successful request in the trailing 24-hour window.
// Missing or contradictory usage is excluded from token sums and marked incomplete.
type ForecastHistory struct {
	AccountUID           string
	Model                string
	Tokens24             int64
	TokensToday          int64
	FirstAt              int64
	LastReset            int64
	AfterResetFirst      int64
	AfterResetTokens     int64
	Incomplete24         bool
	IncompleteToday      bool
	IncompleteAfterReset bool
}

// Nested CASEs keep integer arithmetic safe on both SQLite and PostgreSQL.
// All-zero records cannot distinguish a genuine empty response from absent usage.
const forecastCompleteTokensSQL = `CASE WHEN input_tokens >= 0 AND output_tokens >= 0 THEN
	CASE WHEN input_tokens <= 9223372036854775807 - output_tokens THEN
		(input_tokens > 0 OR output_tokens > 0)
		AND (total_tokens = 0 OR total_tokens = input_tokens + output_tokens)
	ELSE FALSE END ELSE FALSE END`

func readForecastHistory(ctx context.Context, tx *sql.Tx, pg bool, now int64) ([]ForecastHistory, error) {
	// A reset may have been announced up to one day before it became effective,
	// so its small event table needs a 48h window. The large request table stays
	// at 24h. cycle_start, when present, is authoritative for reset membership.
	const q = `WITH resets AS (
		SELECT account_uid,model,MAX(reset_at) AS last_reset FROM model_limits
		WHERE observed_at >= $1 AND observed_at <= $2
			AND reset_at >= $3 AND reset_at <= $2
			AND reset_at > observed_at AND reset_at - observed_at <= 86400
		GROUP BY account_uid,model
	), usage AS (
		SELECT r.account_uid,r.model,r.created_at,r.cycle_start,r.input_tokens,r.output_tokens,
			` + forecastCompleteTokensSQL + ` AS complete,
			COALESCE(z.last_reset,0) AS last_reset,
			CASE WHEN r.cycle_start > r.created_at THEN r.cycle_start ELSE r.created_at END AS first_at,
			CASE WHEN z.last_reset IS NOT NULL AND
				((r.cycle_start >= z.last_reset AND r.cycle_start <= $2)
				OR (r.cycle_start = 0 AND r.created_at >= z.last_reset)) THEN TRUE ELSE FALSE END AS after_reset
		FROM request_logs r LEFT JOIN resets z ON z.account_uid=r.account_uid AND z.model=r.model
		WHERE r.created_at >= $3 AND r.created_at <= $2 AND r.status >= 200 AND r.status < 300
			AND r.account_uid <> ''
	), grouped AS (
		SELECT account_uid,model,
			SUM(CASE WHEN complete AND created_at >= $3 THEN input_tokens + output_tokens ELSE 0 END) AS tokens24,
			SUM(CASE WHEN complete AND created_at >= $4 THEN input_tokens + output_tokens ELSE 0 END) AS tokens_today,
			MIN(CASE WHEN created_at >= $3 THEN created_at END) AS first_at,
			MAX(last_reset) AS last_reset,
			MIN(CASE WHEN after_reset THEN first_at END) AS after_reset_first,
			SUM(CASE WHEN complete AND after_reset THEN input_tokens + output_tokens ELSE 0 END) AS after_reset_tokens,
			MAX(CASE WHEN NOT complete AND created_at >= $3 THEN 1 ELSE 0 END) AS incomplete24,
			MAX(CASE WHEN NOT complete AND created_at >= $4 THEN 1 ELSE 0 END) AS incomplete_today,
			MAX(CASE WHEN NOT complete AND after_reset THEN 1 ELSE 0 END) AS incomplete_after_reset
		FROM usage WHERE created_at >= $3 OR after_reset GROUP BY account_uid,model
	)
	SELECT account_uid,model,tokens24,tokens_today,COALESCE(first_at,0),last_reset,
		COALESCE(after_reset_first,0),after_reset_tokens,incomplete24,incomplete_today,incomplete_after_reset FROM grouped
	UNION ALL
	SELECT account_uid,model,0,0,0,last_reset,0,0,0,0,0 FROM resets z
	WHERE NOT EXISTS (SELECT 1 FROM grouped g WHERE g.account_uid=z.account_uid AND g.model=z.model)
	ORDER BY account_uid,model`
	const day = int64(86400)
	today := ((now + 8*3600) / day * day) - 8*3600
	rows, err := tx.QueryContext(ctx, bindCycle(pg, q), now-2*day, now, now-day, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := []ForecastHistory{}
	for rows.Next() {
		var h ForecastHistory
		if err := rows.Scan(&h.AccountUID, &h.Model, &h.Tokens24, &h.TokensToday, &h.FirstAt,
			&h.LastReset, &h.AfterResetFirst, &h.AfterResetTokens, &h.Incomplete24,
			&h.IncompleteToday, &h.IncompleteAfterReset); err != nil {
			return nil, err
		}
		if ValidForecastModel(h.Model) && h.AccountUID != "" {
			history = append(history, h)
		}
	}
	return history, rows.Err()
}

func readForecastLimits(ctx context.Context, tx *sql.Tx, pg bool, now, earliest int64) ([]ModelCycle, error) {
	limits := []ModelCycle{}
	if earliest == 0 {
		return limits, nil
	}
	// Quota learning is deliberately bounded to cycles that began in the last
	// 48 hours. The existing time indexes bound both scans; cycle_start connects
	// requests to completions even when their start times cross a reset.
	// The latest rejection in each round must still match its mutable cycle:
	// late completions invalidate a snapshot rather than silently truncating it.
	const q = `WITH ranked AS (
		SELECT l.*,ROW_NUMBER() OVER (PARTITION BY account_uid,model,started_at ORDER BY observed_at DESC,event_id DESC) AS rank
		FROM model_limits l WHERE observed_at >= $1 AND observed_at <= $2
			AND started_at >= $1 AND started_at >= $3 AND reset_at <= $2
			AND reset_at > observed_at AND reset_at - observed_at <= 86400
			AND reset_at - started_at BETWEEN 86370 AND 86430
	), candidates AS (
		SELECT l.* FROM ranked l JOIN model_cycles c
			ON c.account_uid=l.account_uid AND c.model=l.model AND c.started_at=l.started_at
		WHERE l.rank=1 AND l.requests>0 AND l.total_tokens>0
			AND l.ends_at=l.reset_at AND c.ends_at=l.reset_at AND c.reset_at=l.reset_at
			AND c.requests=l.requests AND c.total_tokens=l.total_tokens
	)
	SELECT l.account_uid,l.model,l.started_at,l.ends_at,l.reset_at,l.requests,l.total_tokens,
		l.cache_read_tokens,l.output_tokens,l.credits_upstream,l.credits_estimated,l.unknown_requests,
		l.limit_count,l.first_limit_at,l.last_limit_at,l.observed_at
	FROM candidates l
	ORDER BY l.observed_at DESC,l.account_uid,l.model,l.started_at DESC`
	rows, err := tx.QueryContext(ctx, bindCycle(pg, q), now-2*86400, now, earliest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c ModelCycle
		if err := rows.Scan(&c.AccountUID, &c.Model, &c.StartedAt, &c.EndsAt, &c.ResetAt, &c.Requests,
			&c.TotalTokens, &c.CacheReadTokens, &c.OutputTokens, &c.CreditsUpstream, &c.CreditsEstimated,
			&c.UnknownRequests, &c.LimitCount, &c.FirstLimitAt, &c.LastLimitAt, &c.ObservedAt); err != nil {
			return nil, err
		}
		if ValidForecastModel(c.Model) && c.AccountUID != "" {
			limits = append(limits, c)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(limits) == 0 {
		return limits, err
	}
	// Only candidates justify a second bounded request-log aggregation. There
	// is no query per account and an empty candidate set never scans old usage.
	const usageSQL = `SELECT account_uid,model,cycle_start,COUNT(*),
		SUM(CASE WHEN ` + forecastCompleteTokensSQL + ` THEN input_tokens + output_tokens ELSE 0 END),
		SUM(CASE WHEN ` + forecastCompleteTokensSQL + ` THEN 0 ELSE 1 END)
		FROM request_logs WHERE created_at >= $1 AND created_at <= $2
			AND cycle_start >= $1 AND status >= 200 AND status < 300
		GROUP BY account_uid,model,cycle_start`
	rows, err = tx.QueryContext(ctx, bindCycle(pg, usageSQL), now-2*86400, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type key struct {
		uid, model string
		start      int64
	}
	type usage struct{ requests, tokens, missing int64 }
	observed := make(map[key]usage, len(limits))
	for rows.Next() {
		var k key
		var u usage
		if err := rows.Scan(&k.uid, &k.model, &k.start, &u.requests, &u.tokens, &u.missing); err != nil {
			return nil, err
		}
		observed[k] = u
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	complete := limits[:0]
	for _, c := range limits {
		u, found := observed[key{c.AccountUID, c.Model, c.StartedAt}]
		if found && u.missing == 0 && u.requests == c.Requests && u.tokens == c.TotalTokens {
			complete = append(complete, c)
		}
	}
	return complete, nil
}

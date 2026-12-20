package metricsstore

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

type ForecastStore interface {
	QueryForecast(ctx context.Context, now int64, hours int) (ForecastData, error)
	SaveForecast(ctx context.Context, setting ForecastSetting) error
}

type ForecastSetting struct {
	Model       string    `json:"model"`
	DailyTokens int64     `json:"daily_tokens"`
	Rates       []float64 `json:"rates"`
}

type ForecastData struct {
	Settings []ForecastSetting
	Cycles   []ModelCycle
	Samples  []ForecastSample
	Since    int64
	Earliest int64
	History  []ForecastHistory
	Limits   []ModelCycle
}

type ForecastSample struct {
	Model            string  `json:"model"`
	Requests         int64   `json:"requests"`
	Total            int64   `json:"total"`
	Input            int64   `json:"input"`
	Cached           int64   `json:"cached"`
	Output           int64   `json:"output"`
	KnownInput       int64   `json:"known_input"`
	KnownRequests    int64   `json:"known_requests"`
	PaidInput        int64   `json:"paid_input"`
	PaidCached       int64   `json:"paid_cached"`
	PaidOutput       int64   `json:"paid_output"`
	PaidRequests     int64   `json:"paid_requests"`
	PaidCredits      float64 `json:"paid_credits"`
	UnpricedRequests int64   `json:"unpriced_requests"`
	UnpricedInput    int64   `json:"unpriced_input"`
	UnpricedCached   int64   `json:"unpriced_cached"`
	UnpricedOutput   int64   `json:"unpriced_output"`
	MissingRequests  int64   `json:"missing_requests"`
	Credits          float64 `json:"credits"`
	ActualTokens     int64   `json:"actual_tokens"`
	ActualCredits    float64 `json:"actual_credits"`
	ActualRequests   int64   `json:"actual_requests"`
}

// Add combines usage from another model name while keeping the receiver's model.
func (s *ForecastSample) Add(other ForecastSample) {
	s.Requests += other.Requests
	s.Total += other.Total
	s.Input += other.Input
	s.Cached += other.Cached
	s.Output += other.Output
	s.KnownInput += other.KnownInput
	s.KnownRequests += other.KnownRequests
	s.PaidInput += other.PaidInput
	s.PaidCached += other.PaidCached
	s.PaidOutput += other.PaidOutput
	s.PaidRequests += other.PaidRequests
	s.PaidCredits += other.PaidCredits
	s.UnpricedRequests += other.UnpricedRequests
	s.UnpricedInput += other.UnpricedInput
	s.UnpricedCached += other.UnpricedCached
	s.UnpricedOutput += other.UnpricedOutput
	s.MissingRequests += other.MissingRequests
	s.Credits += other.Credits
	s.ActualTokens += other.ActualTokens
	s.ActualCredits += other.ActualCredits
	s.ActualRequests += other.ActualRequests
}

func (s *Store) QueryForecast(ctx context.Context, now int64, hours int) (ForecastData, error) {
	return queryForecast(ctx, s.db, false, now, hours)
}

func (s *PostgresStore) QueryForecast(ctx context.Context, now int64, hours int) (ForecastData, error) {
	return queryForecast(ctx, s.db, true, now, hours)
}

func (s *Store) SaveForecast(ctx context.Context, setting ForecastSetting) error {
	return saveForecast(ctx, s.db, false, setting)
}

func (s *PostgresStore) SaveForecast(ctx context.Context, setting ForecastSetting) error {
	return saveForecast(ctx, s.db, true, setting)
}

func saveForecast(ctx context.Context, db *sql.DB, pg bool, s ForecastSetting) error {
	var input, cached, output any
	if s.Rates != nil {
		if len(s.Rates) != 3 {
			return fmt.Errorf("forecast requires three rates")
		}
		for _, rate := range s.Rates {
			if rate < 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				return fmt.Errorf("forecast rates must be finite and nonnegative")
			}
		}
		input, cached, output = s.Rates[0], s.Rates[1], s.Rates[2]
	}
	const upsert = `INSERT INTO model_forecast_settings (model,daily_tokens,input_rate,cached_rate,output_rate)
	VALUES($1,$2,$3,$4,$5) ON CONFLICT(model) DO UPDATE SET daily_tokens=excluded.daily_tokens,
	input_rate=excluded.input_rate,cached_rate=excluded.cached_rate,output_rate=excluded.output_rate`
	_, err := db.ExecContext(ctx, bindCycle(pg, upsert), s.Model, s.DailyTokens, input, cached, output)
	return err
}

func queryForecast(ctx context.Context, db *sql.DB, pg bool, now int64, hours int) (ForecastData, error) {
	if hours != 1 && hours != 6 && hours != 24 {
		return ForecastData{}, fmt.Errorf("invalid forecast window")
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if pg {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return ForecastData{}, err
	}
	defer tx.Rollback()

	data := ForecastData{Since: now - int64(hours)*3600}
	var earliest sql.NullInt64
	if err = tx.QueryRowContext(ctx, `SELECT MIN(created_at) FROM request_logs`).Scan(&earliest); err != nil {
		return ForecastData{}, fmt.Errorf("query forecast coverage: %w", err)
	}
	if earliest.Valid {
		data.Earliest = earliest.Int64
		data.Since = min(now, max(data.Since, earliest.Int64))
	}
	if data.Settings, err = readForecastSettings(ctx, tx); err != nil {
		return ForecastData{}, fmt.Errorf("query forecast settings: %w", err)
	}
	if data.Cycles, err = readForecastCycles(ctx, tx, pg, now); err != nil {
		return ForecastData{}, fmt.Errorf("query forecast cycles: %w", err)
	}
	if data.Samples, err = readForecastSamples(ctx, tx, pg, data.Since, now); err != nil {
		return ForecastData{}, fmt.Errorf("query forecast samples: %w", err)
	}
	if data.History, err = readForecastHistory(ctx, tx, pg, now); err != nil {
		return ForecastData{}, fmt.Errorf("query forecast history: %w", err)
	}
	if data.Limits, err = readForecastLimits(ctx, tx, pg, now, data.Earliest); err != nil {
		return ForecastData{}, fmt.Errorf("query forecast limits: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return ForecastData{}, err
	}
	return data, nil
}

func readForecastSettings(ctx context.Context, tx *sql.Tx) ([]ForecastSetting, error) {
	rows, err := tx.QueryContext(ctx, `SELECT model,daily_tokens,input_rate,cached_rate,output_rate
	FROM model_forecast_settings ORDER BY model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	settings := []ForecastSetting{}
	for rows.Next() {
		var s ForecastSetting
		var input, cached, output sql.NullFloat64
		if err = rows.Scan(&s.Model, &s.DailyTokens, &input, &cached, &output); err != nil {
			return nil, err
		}
		if input.Valid {
			s.Rates = []float64{input.Float64, cached.Float64, output.Float64}
		}
		settings = append(settings, s)
	}
	return settings, rows.Err()
}

func readForecastCycles(ctx context.Context, tx *sql.Tx, pg bool, now int64) ([]ModelCycle, error) {
	const q = `SELECT ` + cycleColumns + ` FROM model_cycles
	WHERE started_at<=$1 AND ends_at>$2 ORDER BY ends_at,account_uid,model,started_at`
	rows, err := tx.QueryContext(ctx, bindCycle(pg, q), now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cycles := []ModelCycle{}
	for rows.Next() {
		var c ModelCycle
		if err = rows.Scan(&c.AccountUID, &c.Model, &c.StartedAt, &c.EndsAt, &c.ResetAt, &c.Requests,
			&c.TotalTokens, &c.CacheReadTokens, &c.OutputTokens, &c.CreditsUpstream, &c.CreditsEstimated,
			&c.UnknownRequests, &c.LimitCount, &c.FirstLimitAt, &c.LastLimitAt); err != nil {
			return nil, err
		}
		if ValidForecastModel(c.Model) {
			cycles = append(cycles, c)
		}
	}
	return cycles, rows.Err()
}

func readForecastSamples(ctx context.Context, tx *sql.Tx, pg bool, since, now int64) ([]ForecastSample, error) {
	const q = `WITH usage AS (
		SELECT model,total_tokens,input_tokens,cache_read_tokens,output_tokens,credits_consumed,
			status >= 200 AND status < 300 AS successful,
			(cache_read_known = 1 OR cache_read_tokens > 0)
				AND cache_read_tokens BETWEEN 0 AND input_tokens AS cache_known,
			credit_source = 'upstream' AND credits_consumed BETWEEN 0 AND 1.7976931348623157e308 AS paid
		FROM request_logs
		WHERE created_at >= $1 AND created_at <= $2
			AND LENGTH(model) BETWEEN 1 AND 256
			AND LOWER(model) NOT LIKE 'codearts/%' AND LOWER(model) NOT LIKE 'raccoon/%'
	), classified AS (
		SELECT *,
			successful AND (` + forecastCompleteTokensSQL + `) AS complete,
			CASE WHEN input_tokens > 0 THEN input_tokens ELSE 0 END AS usage_input,
			CASE WHEN output_tokens > 0 THEN output_tokens ELSE 0 END AS usage_output,
			CASE WHEN successful AND cache_known AND output_tokens >= 0 AND total_tokens >= 0
				AND (input_tokens > 0 OR output_tokens > 0)
				THEN total_tokens = 0 OR total_tokens - input_tokens = output_tokens
				ELSE FALSE END AS priceable
		FROM usage
		WHERE successful OR paid
	)
	SELECT model,
		COUNT(*) FILTER (WHERE successful),
		SUM(CASE WHEN successful THEN CASE WHEN total_tokens > 0 THEN total_tokens
			WHEN total_tokens = 0 AND input_tokens >= 0 AND output_tokens >= 0
				THEN input_tokens + output_tokens ELSE 0 END ELSE 0 END),
		SUM(CASE WHEN successful THEN usage_input ELSE 0 END),
		SUM(CASE WHEN successful AND cache_known THEN cache_read_tokens ELSE 0 END),
		SUM(CASE WHEN successful THEN usage_output ELSE 0 END),
		SUM(CASE WHEN successful AND cache_known THEN input_tokens ELSE 0 END),
		COUNT(*) FILTER (WHERE successful AND cache_known),
		SUM(CASE WHEN priceable AND paid THEN input_tokens ELSE 0 END),
		SUM(CASE WHEN priceable AND paid THEN cache_read_tokens ELSE 0 END),
		SUM(CASE WHEN priceable AND paid THEN output_tokens ELSE 0 END),
		COUNT(*) FILTER (WHERE priceable AND paid),
		SUM(CASE WHEN priceable AND paid THEN credits_consumed ELSE 0 END),
		COUNT(*) FILTER (WHERE priceable AND NOT paid),
		SUM(CASE WHEN priceable AND NOT paid THEN input_tokens ELSE 0 END),
		SUM(CASE WHEN priceable AND NOT paid THEN cache_read_tokens ELSE 0 END),
		SUM(CASE WHEN priceable AND NOT paid THEN output_tokens ELSE 0 END),
		COUNT(*) FILTER (WHERE successful AND NOT priceable AND NOT paid),
		SUM(CASE WHEN paid THEN credits_consumed ELSE 0 END),
		SUM(CASE WHEN complete AND paid THEN input_tokens + output_tokens ELSE 0 END),
		SUM(CASE WHEN complete AND paid THEN credits_consumed ELSE 0 END),
		COUNT(*) FILTER (WHERE complete AND paid)
	FROM classified GROUP BY model ORDER BY model`
	rows, err := tx.QueryContext(ctx, bindCycle(pg, q), since, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []ForecastSample{}
	for rows.Next() {
		var s ForecastSample
		if err = rows.Scan(&s.Model, &s.Requests, &s.Total, &s.Input, &s.Cached, &s.Output,
			&s.KnownInput, &s.KnownRequests, &s.PaidInput, &s.PaidCached, &s.PaidOutput, &s.PaidRequests,
			&s.PaidCredits, &s.UnpricedRequests, &s.UnpricedInput, &s.UnpricedCached, &s.UnpricedOutput,
			&s.MissingRequests, &s.Credits, &s.ActualTokens, &s.ActualCredits, &s.ActualRequests); err != nil {
			return nil, err
		}
		if ValidForecastModel(s.Model) {
			samples = append(samples, s)
		}
	}
	return samples, rows.Err()
}

// ValidForecastModel keeps the forecast settings and usage in the WorkBuddy namespace.
func ValidForecastModel(model string) bool {
	lower := strings.ToLower(model)
	return model != "" && model != "-" && lower != "unknown" && len(model) <= 256 &&
		!strings.HasPrefix(lower, "codearts/") && !strings.HasPrefix(lower, "raccoon/") && utf8.ValidString(model) &&
		strings.IndexFunc(model, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

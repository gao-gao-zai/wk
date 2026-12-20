// Package metricsstore persists aggregate request metrics in SQLite.
package metricsstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Snapshot is the persisted aggregate used by the HTTP status endpoints.
type Snapshot struct {
	Requests         int64   `json:"requests"`
	Successes        int64   `json:"successes"`
	Failures         int64   `json:"failures"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	CacheRead        int64   `json:"cache_read_tokens"`
	CacheWrite       int64   `json:"cache_write_tokens"`
	ToolCalls        int64   `json:"tool_calls"`
	TTFBMillis       int64   `json:"ttfb_millis"`
	TTFBSamples      int64   `json:"ttfb_samples"`
	LatencyMillis    int64   `json:"latency_millis"`
	CreditsConsumed  float64 `json:"credits_consumed"`
	CreditsUpstream  float64 `json:"credits_upstream"`
	CreditsEstimated float64 `json:"credits_estimated"`
	CreditRequests   int64   `json:"credit_requests"`
	LastRequestUnix  int64   `json:"last_request_at"`
}

// RequestRecord stores request-level metadata without prompts or response text.
type RequestRecord struct {
	DispatchedAt          int64   `json:"-"` // Final WorkBuddy attempt, used only to assign the usage cycle.
	UpstreamAttempts      int     `json:"upstream_attempts,omitempty"`
	QueueWaitMillis       int64   `json:"queue_wait_millis,omitempty"`
	ID                    string  `json:"id"`
	CreatedAt             int64   `json:"created_at"`
	Route                 string  `json:"route"`
	Model                 string  `json:"model"`
	Mode                  string  `json:"mode"`
	Status                int     `json:"status"`
	AccountUID            string  `json:"account_uid,omitempty"`
	AccountRegion         string  `json:"account_region,omitempty"`
	RequestedOutputTokens int64   `json:"requested_output_tokens"`
	InputTokens           int64   `json:"input_tokens"`
	OutputTokens          int64   `json:"output_tokens"`
	TotalTokens           int64   `json:"total_tokens"`
	CacheReadTokens       int64   `json:"cache_read_tokens"`
	CacheReadKnown        bool    `json:"-"`
	CacheWriteTokens      int64   `json:"cache_write_tokens"`
	ToolCalls             int64   `json:"tool_calls"`
	TTFBMillis            int64   `json:"ttfb_millis"`
	LatencyMillis         int64   `json:"latency_millis"`
	CreditsConsumed       float64 `json:"credits_consumed"`
	CreditSource          string  `json:"credit_source"`
	Passthrough           bool    `json:"passthrough"`
	ErrorCode             string  `json:"error_code,omitempty"`
	ErrorMessage          string  `json:"error_message,omitempty"`
}

// Store is safe for concurrent request completion writes.
type Store struct {
	db            *sql.DB
	mu            sync.Mutex
	requestWrites int
	retention     atomic.Pointer[Retention]
}

// Backend is the common persistence contract used by the server. Store and
// PostgresStore both implement it, allowing deployments to switch databases
// without changing request handling code.
type Backend interface {
	Add(Snapshot) error
	AddCredit(float64, string) error
	RecordRequest(RequestRecord) error
	RecordCompletion(Snapshot, RequestRecord) error
	ReconcileRequestCredit(string, float64) error
	QueryRequests(RequestFilter) ([]RequestRecord, error)
	SummarizeRequests(RequestFilter) (RequestSummary, error)
	Snapshot() (Snapshot, error)
	// SetRetention 运行时更新 request_logs 保留策略（WebUI 即时生效）。
	SetRetention(Retention)
	// RetentionPolicy 返回当前策略（回显用）。
	RetentionPolicy() Retention
	Close() error
}

// RequestFilter describes searchable conditions for request log queries.
// Zero-value fields are ignored, so an empty filter matches everything.
// Limit caps the returned rows only; SummarizeRequests ignores it.
type RequestFilter struct {
	Limit         int
	SinceUnix     int64 // 只保留 created_at >= SinceUnix 的行
	UntilUnix     int64 // 只保留 created_at <= UntilUnix 的行
	Model         string
	Route         string
	AccountUID    string
	Region        string
	Status        int   // 精确状态码；0 = 不过滤
	Success       *bool // nil = 不过滤；true = 2xx；false = 非 2xx
	ErrorCode     string
	ID            string
	TTFBMinMillis int64 // 首字时间下限（含）；ttfb_millis=0 的行会被 min>0 排除
	TTFBMaxMillis int64 // 首字时间上限（含）
}

// RequestSummary aggregates all request logs matching a filter. Unlike the
// row query it is not capped by Limit, so a windowed dashboard can show exact
// totals even when the matching rows far exceed the page size.
type RequestSummary struct {
	RaccoonPointsUpstream   float64             `json:"raccoon_points_upstream"`
	RaccoonPointsEstimated  float64             `json:"raccoon_points_estimated"`
	RaccoonKnownRequests    int64               `json:"raccoon_known_requests"`
	Requests                int64               `json:"requests"`
	Successes               int64               `json:"successes"`
	Failures                int64               `json:"failures"`
	InputTokens             int64               `json:"input_tokens"`
	OutputTokens            int64               `json:"output_tokens"`
	TotalTokens             int64               `json:"total_tokens"`
	CacheReadTokens         int64               `json:"cache_read_tokens"`
	CacheWriteTokens        int64               `json:"cache_write_tokens"`
	ToolCalls               int64               `json:"tool_calls"`
	TTFBMillisSum           int64               `json:"ttfb_millis_sum"`
	TTFBSamples             int64               `json:"ttfb_samples"`
	LatencyMillisSum        int64               `json:"latency_millis_sum"`
	CreditsConsumed         float64             `json:"credits_consumed"`
	CreditsUpstream         float64             `json:"credits_upstream"`
	CreditsEstimated        float64             `json:"credits_estimated"`
	CreditUpstreamRequests  int64               `json:"credit_upstream_requests"`
	CreditEstimatedRequests int64               `json:"credit_estimated_requests"`
	CreditUnknownRequests   int64               `json:"credit_unknown_requests"`
	Coverage                *RequestLogCoverage `json:"coverage,omitempty"`
}

// RequestLogCoverage describes global retained history, not the first matching
// model/account row. StartsBeforeRetained reports an unavailable range; it
// does not claim that a newly installed service has deleted older requests.
type RequestLogCoverage struct {
	EarliestRetainedAt   int64 `json:"earliest_retained_at"`
	LatestRetainedAt     int64 `json:"latest_retained_at"`
	RequestedSince       int64 `json:"requested_since"`
	RequestedUntil       int64 `json:"requested_until"`
	RetentionRows        int   `json:"retention_rows"`
	RetentionSeconds     int64 `json:"retention_seconds"`
	StartsBeforeRetained bool  `json:"starts_before_retained"`
}

// maxRequestLogs 是 Retention.MaxRows 为零（不限条数）时的兜底上限。
// 零值兜底是为了防止"两个条件都没配"时表无限增长；只要显式配置了
// 任一条件（rows 或 days），兜底不再参与。
const maxRequestLogs = 10000

// Retention 描述 request_logs 的保留策略：两个条件**同时**生效，
// 满足任一即删除（超过天数的老行、超过条数的旧行）。
//   - MaxRows：最多保留的行数；0 = 不限条数（仅按时间）。
//   - MaxAge：最早保留的时间窗；0 = 不限时间（仅按条数）。
//   - 两者都为 0 时退化为 maxRequestLogs 兜底（与旧行为一致）。
//
// 无锁读取：写路径每 N 条修剪一次，用 atomic.Pointer 快照。
type Retention struct {
	MaxRows int
	MaxAge  time.Duration
}

// cutoffUnix 返回时间条件的最老 created_at（秒）；0 = 无时间条件。
func (r Retention) cutoffUnix(now time.Time) int64 {
	if r.MaxAge <= 0 {
		return 0
	}
	return now.Add(-r.MaxAge).Unix()
}

// rowsCap 返回条数上限；0 = 不按条数删。
func (r Retention) rowsCap() int {
	if r.MaxRows < 0 {
		return 0
	}
	if r.MaxRows == 0 && r.MaxAge <= 0 {
		return maxRequestLogs // 双零兜底，见类型注释
	}
	return r.MaxRows
}

// orDefault 给 Open 时的初值归一：零值 → 旧默认（1 万条）。
func (r Retention) OrDefault() Retention {
	if r.MaxRows == 0 && r.MaxAge <= 0 {
		return Retention{MaxRows: maxRequestLogs}
	}
	return r
}

func Open(path string, retention ...Retention) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create metrics directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// synchronous=NORMAL：WAL 下只对 checkpoint 落盘做 fsync，事务提交不等
	// fsync。掉电最多丢最后几个事务（指标/请求日志，非账务数据），不会损坏
	// 库；换来的是每个请求出口的 RecordCompletion 不再卡在磁盘 fsync 上——
	// 450 并发流式请求同时收尾时，这正是 p99 尾延迟的来源之一。
	if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA synchronous=NORMAL;`); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS metrics (id INTEGER PRIMARY KEY CHECK (id = 1), data TEXT NOT NULL, updated_at INTEGER NOT NULL)`); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS request_logs (
		log_id INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		route TEXT NOT NULL,
		model TEXT NOT NULL,
		mode TEXT NOT NULL,
		status INTEGER NOT NULL,
		account_uid TEXT NOT NULL DEFAULT '',
		account_region TEXT NOT NULL DEFAULT '',
		requested_output_tokens INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		tool_calls INTEGER NOT NULL DEFAULT 0,
		ttfb_millis INTEGER NOT NULL DEFAULT 0,
		latency_millis INTEGER NOT NULL DEFAULT 0,
		credits_consumed REAL NOT NULL DEFAULT 0,
		credit_source TEXT NOT NULL DEFAULT '',
		passthrough INTEGER NOT NULL DEFAULT 0,
		error_code TEXT NOT NULL DEFAULT '',
		error_message TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		db.Close()
		return nil, err
	}
	// Keep existing installations compatible when request_logs was created by
	// an earlier version without the human-readable error detail column.
	if _, err := db.Exec(`ALTER TABLE request_logs ADD COLUMN error_message TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`ALTER TABLE request_logs ADD COLUMN account_region TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		db.Close()
		return nil, err
	}
	// Older installations used the externally supplied id as the primary key.
	// Migrate those tables to an internal row id so repeated/empty external IDs
	// remain distinct while preserving the public id field and all rows.
	if err := migrateRequestLogs(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	for _, definition := range []string{
		"upstream_attempts INTEGER NOT NULL DEFAULT 0",
		"queue_wait_millis INTEGER NOT NULL DEFAULT 0",
		"cycle_start INTEGER NOT NULL DEFAULT 0",
		"cache_read_known INTEGER NOT NULL DEFAULT 0",
	} {
		if _, err := db.Exec(`ALTER TABLE request_logs ADD COLUMN ` + definition); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			db.Close()
			return nil, err
		}
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS request_logs_created_at_idx ON request_logs(created_at DESC)`); err != nil {
		db.Close()
		return nil, err
	}
	if err := initCycles(ctx, db, false); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db}
	if len(retention) > 0 {
		s.SetRetention(retention[0])
	} else {
		s.SetRetention(Retention{}) // orDefault → 旧默认 1 万条
	}
	return s, nil
}

func migrateRequestLogs(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(request_logs)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var hasLogID, idPrimary bool
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == "log_id" {
			hasLogID = true
		}
		if name == "id" && pk != 0 {
			idPrimary = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if hasLogID || !idPrimary {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `ALTER TABLE request_logs RENAME TO request_logs_legacy`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE request_logs (
		log_id INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		route TEXT NOT NULL,
		model TEXT NOT NULL,
		mode TEXT NOT NULL,
		status INTEGER NOT NULL,
		account_uid TEXT NOT NULL DEFAULT '',
		account_region TEXT NOT NULL DEFAULT '',
		requested_output_tokens INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0,
		tool_calls INTEGER NOT NULL DEFAULT 0,
		ttfb_millis INTEGER NOT NULL DEFAULT 0,
		latency_millis INTEGER NOT NULL DEFAULT 0,
		credits_consumed REAL NOT NULL DEFAULT 0,
		credit_source TEXT NOT NULL DEFAULT '',
		passthrough INTEGER NOT NULL DEFAULT 0,
		error_code TEXT NOT NULL DEFAULT '',
		error_message TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO request_logs(id, created_at, route, model, mode, status, account_uid, account_region, requested_output_tokens, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, tool_calls, ttfb_millis, latency_millis, credits_consumed, credit_source, passthrough, error_code, error_message)
		SELECT id, created_at, route, model, mode, status, account_uid, '', requested_output_tokens, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, tool_calls, ttfb_millis, latency_millis, credits_consumed, credit_source, passthrough, error_code, error_message FROM request_logs_legacy`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DROP TABLE request_logs_legacy`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS request_logs_created_at_idx ON request_logs(created_at DESC)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Add(delta Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return addDelta(s.db, delta)
}

type metricsExecutor interface {
	QueryRow(query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

func addDelta(db metricsExecutor, delta Snapshot) error {
	current, err := readSnapshot(db)
	if err != nil {
		return err
	}
	current.Requests += delta.Requests
	current.Successes += delta.Successes
	current.Failures += delta.Failures
	current.InputTokens += delta.InputTokens
	current.OutputTokens += delta.OutputTokens
	current.TotalTokens += delta.TotalTokens
	current.CacheRead += delta.CacheRead
	current.CacheWrite += delta.CacheWrite
	current.ToolCalls += delta.ToolCalls
	current.TTFBMillis += delta.TTFBMillis
	current.TTFBSamples += delta.TTFBSamples
	current.LatencyMillis += delta.LatencyMillis
	current.CreditsConsumed += delta.CreditsConsumed
	current.CreditsUpstream += delta.CreditsUpstream
	current.CreditsEstimated += delta.CreditsEstimated
	current.CreditRequests += delta.CreditRequests
	if delta.LastRequestUnix > current.LastRequestUnix {
		current.LastRequestUnix = delta.LastRequestUnix
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO metrics(id, data, updated_at) VALUES(1, ?, ?) ON CONFLICT(id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at`, string(raw), time.Now().Unix())
	return err
}

func (s *Store) AddCredit(consumed float64, source string) error {
	if consumed <= 0 {
		return nil
	}
	delta := Snapshot{CreditsConsumed: consumed, CreditRequests: 1}
	switch source {
	case "upstream":
		delta.CreditsUpstream = consumed
	case "estimated":
		delta.CreditsEstimated = consumed
	}
	return s.Add(delta)
}

func (s *Store) RecordRequest(record RequestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := insertRequest(s.db, record, nil, s.requestWrites+1, s.RetentionPolicy())
	if err == nil {
		s.requestWrites++
	}
	return err
}

// RecordCompletion commits usage, credits and the request log together. One
// durable transaction replaces up to three separate commits per HTTP request;
// failures roll back both the counters and the log, without an async loss window.
func (s *Store) RecordCompletion(delta Snapshot, record RequestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = addDelta(tx, delta); err != nil {
		return err
	}
	if err = insertRequest(tx, record, cycleArgs(record, delta.LastRequestUnix), s.requestWrites+1, s.RetentionPolicy()); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.requestWrites++
	}
	return err
}

// ReconcileRequestCredit replaces an estimated/unknown charge with the
// authoritative billing-meter value for a request ID.
func (s *Store) ReconcileRequestCredit(id string, credit float64) error {
	if id == "" || credit < 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var uid, model string
	var start int64
	var old float64
	var source string
	err = tx.QueryRow(`SELECT credits_consumed, credit_source,account_uid,model,cycle_start FROM request_logs WHERE id=? AND model NOT LIKE 'raccoon/%' AND model NOT LIKE 'codearts/%' ORDER BY log_id DESC LIMIT 1`, id).Scan(&old, &source, &uid, &model, &start)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if source == "upstream" && old == credit {
		return nil
	}
	delta := Snapshot{CreditsConsumed: credit - old, CreditsUpstream: credit - old}
	switch source {
	case "estimated":
		delta.CreditsEstimated = -old
		delta.CreditsUpstream = credit
	case "unknown":
		delta.CreditRequests = 1
		delta.CreditsUpstream = credit
	}
	if err = addDelta(tx, delta); err != nil {
		return err
	}
	if err = correctCycle(tx, false, uid, model, start, source, old, credit); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE request_logs SET credits_consumed=?, credit_source='upstream' WHERE log_id=(SELECT log_id FROM request_logs WHERE id=? AND model NOT LIKE 'raccoon/%' AND model NOT LIKE 'codearts/%' ORDER BY log_id DESC LIMIT 1)`, credit, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetRetention 更新保留策略（运行时可调，WebUI 即时生效）。下一次
// 修剪（每 100 条写入触发一次）按新值执行；atomic 保证无锁读取。
func (s *Store) SetRetention(r Retention) {
	s.retention.Store(&r)
}

// RetentionPolicy 返回当前策略（观测/回显用）。
func (s *Store) RetentionPolicy() Retention {
	if p := s.retention.Load(); p != nil {
		return *p
	}
	return Retention{}
}

func insertRequest(db metricsExecutor, record RequestRecord, usage []any, writes int, retention Retention) error {
	var start int64
	if usage != nil {
		if err := db.QueryRow(bindCycle(false, cycleUpsert), usage...).Scan(&start); err != nil {
			return err
		}
	}
	_, err := db.Exec(`INSERT INTO request_logs(
		id, created_at, route, model, mode, status, account_uid, account_region, requested_output_tokens,
		input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens,
		tool_calls, ttfb_millis, latency_millis, credits_consumed, credit_source,
		passthrough, error_code, error_message, upstream_attempts, queue_wait_millis, cycle_start, cache_read_known
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.CreatedAt, record.Route, record.Model, record.Mode, record.Status, record.AccountUID, record.AccountRegion, record.RequestedOutputTokens,
		record.InputTokens, record.OutputTokens, record.TotalTokens, record.CacheReadTokens, record.CacheWriteTokens,
		record.ToolCalls, record.TTFBMillis, record.LatencyMillis, record.CreditsConsumed, record.CreditSource,
		boolInt(record.Passthrough), record.ErrorCode, record.ErrorMessage, record.UpstreamAttempts, record.QueueWaitMillis, start, boolInt(record.CacheReadKnown),
	)
	if err == nil && writes%4096 == 0 {
		err = pruneCycles(db, false)
	}
	if err == nil && writes%100 == 0 {
		err = trimRequestLogs(db, retention)
	}
	return err
}

// trimRequestLogs 按保留策略删除旧行：时间条件（created_at 早于截止）与
// 条数条件（按 created_at DESC 保留前 rowsCap 行）同时生效，任一命中即删。
// 两个条件都为空时什么都不做（但 rowsCap 的双零兜底保证不会走到这里，
// 除非调用方显式传零值——那也符合"不限"的字面语义，尊重之）。
func trimRequestLogs(db metricsExecutor, retention Retention) error {
	cutoff := retention.cutoffUnix(time.Now())
	rowsCap := retention.rowsCap()
	if cutoff == 0 && rowsCap == 0 {
		return nil
	}
	var err error
	if cutoff > 0 {
		if _, err = db.Exec(`DELETE FROM request_logs WHERE created_at < ?`, cutoff); err != nil {
			return err
		}
	}
	if rowsCap > 0 {
		_, err = db.Exec(`DELETE FROM request_logs WHERE rowid IN (
			SELECT rowid FROM request_logs ORDER BY created_at DESC, rowid DESC LIMIT -1 OFFSET ?
		)`, rowsCap)
	}
	return err
}

func (s *Store) RecentRequests(limit int) ([]RequestRecord, error) {
	return s.QueryRequests(RequestFilter{Limit: limit})
}

// QueryRequests returns request log rows matching the filter, newest first.
func (s *Store) QueryRequests(filter RequestFilter) ([]RequestRecord, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	where, args := requestFilterWhere(filter, "?")
	rows, err := s.db.Query(`SELECT id, created_at, route, model, mode, status, account_uid, account_region, requested_output_tokens,
		input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens,
		tool_calls, ttfb_millis, latency_millis, credits_consumed, credit_source, passthrough, error_code, error_message, upstream_attempts, queue_wait_millis, cache_read_known
		FROM request_logs`+where+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RequestRecord
	for rows.Next() {
		var record RequestRecord
		var passthrough, cacheReadKnown int
		if err := rows.Scan(&record.ID, &record.CreatedAt, &record.Route, &record.Model, &record.Mode, &record.Status, &record.AccountUID, &record.AccountRegion, &record.RequestedOutputTokens,
			&record.InputTokens, &record.OutputTokens, &record.TotalTokens, &record.CacheReadTokens, &record.CacheWriteTokens,
			&record.ToolCalls, &record.TTFBMillis, &record.LatencyMillis, &record.CreditsConsumed, &record.CreditSource, &passthrough, &record.ErrorCode, &record.ErrorMessage, &record.UpstreamAttempts, &record.QueueWaitMillis, &cacheReadKnown); err != nil {
			return nil, err
		}
		record.Passthrough = passthrough != 0
		record.CacheReadKnown = cacheReadKnown == 1
		out = append(out, record)
	}
	return out, rows.Err()
}

// SummarizeRequests aggregates every matching row without a LIMIT cap.
// COALESCE keeps SUM() NULL on an empty match set from failing the scan.
func (s *Store) SummarizeRequests(filter RequestFilter) (RequestSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return summarizeRequests(s.db, filter, "?", s.RetentionPolicy())
}

// requestFilterWhere builds the shared SQL WHERE clause and bound arguments
// for request log queries. placeholder is the dialect marker ("?" for SQLite,
// "$N" for Postgres). The returned clause is either empty or begins with
// " WHERE ".
func requestFilterWhere(filter RequestFilter, placeholder string) (string, []any) {
	useDollar := placeholder != "?"
	args := []any{}
	next := 1
	// ph 返回下一个占位符并把 arg 追加到参数列表。
	ph := func(arg any) string {
		var p string
		if useDollar {
			p = fmt.Sprintf("$%d", next)
		} else {
			p = "?"
		}
		next++
		args = append(args, arg)
		return p
	}
	var clauses []string
	if filter.SinceUnix > 0 {
		clauses = append(clauses, "created_at >= "+ph(filter.SinceUnix))
	}
	if filter.UntilUnix > 0 {
		clauses = append(clauses, "created_at <= "+ph(filter.UntilUnix))
	}
	if filter.Model != "" {
		clauses = append(clauses, "model = "+ph(filter.Model))
	}
	if filter.Route != "" {
		clauses = append(clauses, "route = "+ph(filter.Route))
	}
	if filter.AccountUID != "" {
		clauses = append(clauses, "account_uid = "+ph(filter.AccountUID))
	}
	if filter.Region != "" {
		clauses = append(clauses, "account_region = "+ph(filter.Region))
	}
	if filter.Status != 0 {
		clauses = append(clauses, "status = "+ph(filter.Status))
	}
	if filter.Success != nil && *filter.Success {
		clauses = append(clauses, "status >= 200 AND status < 300")
	} else if filter.Success != nil {
		clauses = append(clauses, "(status < 200 OR status >= 300)")
	}
	if filter.ErrorCode != "" {
		clauses = append(clauses, "error_code = "+ph(filter.ErrorCode))
	}
	if filter.ID != "" {
		clauses = append(clauses, "id = "+ph(filter.ID))
	}
	if filter.TTFBMinMillis > 0 {
		clauses = append(clauses, "ttfb_millis >= "+ph(filter.TTFBMinMillis))
	}
	if filter.TTFBMaxMillis > 0 {
		clauses = append(clauses, "ttfb_millis <= "+ph(filter.TTFBMaxMillis))
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func (s *Store) Snapshot() (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Store) snapshotLocked() (Snapshot, error) {
	return readSnapshot(s.db)
}

func readSnapshot(db metricsExecutor) (Snapshot, error) {
	var raw string
	err := db.QueryRow(`SELECT data FROM metrics WHERE id=1`).Scan(&raw)
	if err == sql.ErrNoRows {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	var snapshot Snapshot
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		return Snapshot{}, fmt.Errorf("decode metrics: %w", err)
	}
	return snapshot, nil
}

func (s *Store) Close() error { return s.db.Close() }

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

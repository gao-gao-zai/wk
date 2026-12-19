// Package coordination serializes overlapping local release processes through
// one PostgreSQL authority. It deliberately has no file or memory fallback.
package coordination

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type Store struct {
	db      *sql.DB
	domain  string
	watchMu sync.Mutex
	watcher *changeListener
	closed  bool
}

func OpenPostgres(ctx context.Context, dsn, domain string) (*Store, error) {
	if strings.TrimSpace(dsn) == "" || strings.TrimSpace(domain) == "" || len(domain) > 200 {
		return nil, errors.New("overlap coordination requires a PostgreSQL DSN and a domain")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open coordination database: %w", err)
	}
	s := &Store{db: db, domain: domain}
	if err = db.PingContext(ctx); err == nil {
		_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS wb2api_coordination_state (
			domain TEXT NOT NULL, key TEXT NOT NULL, value JSONB NOT NULL DEFAULT 'null',
			revision BIGINT NOT NULL DEFAULT 0, PRIMARY KEY(domain, key))`)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize coordination database: %w", err)
	}
	return s, nil
}

func (s *Store) Domain() string { return s.domain }
func (s *Store) Close() error {
	s.watchMu.Lock()
	s.closed = true
	w := s.watcher
	if w != nil {
		w.cancel()
	}
	s.watchMu.Unlock()
	if w != nil {
		<-w.done
	}
	return s.db.Close()
}

// Tx owns a row lock until Commit or Rollback. Never hold it across an upstream
// generation; credential refresh has its own independent row and deadline.
type Tx struct {
	tx              *sql.Tx
	db              *sql.DB
	written, notify bool
	domain, key     string
	value           json.RawMessage
	ctx             context.Context
}

func (s *Store) Begin(ctx context.Context, key string) (*Tx, error) {
	if strings.TrimSpace(key) == "" || len(key) > 500 {
		return nil, errors.New("invalid coordination key")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, `INSERT INTO wb2api_coordination_state(domain,key) VALUES($1,$2) ON CONFLICT DO NOTHING`, s.domain, key); err != nil {
		return nil, err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT value FROM wb2api_coordination_state WHERE domain=$1 AND key=$2 FOR UPDATE`, s.domain, key).Scan(&raw); err != nil {
		return nil, err
	}
	ok = true
	return &Tx{tx: tx, db: s.db, domain: s.domain, key: key, value: append(json.RawMessage(nil), raw...), ctx: ctx}, nil
}

func (t *Tx) Value() json.RawMessage { return append(json.RawMessage(nil), t.value...) }
func (t *Tx) Rollback() error        { return t.tx.Rollback() }
func (t *Tx) Write(value json.RawMessage) error {
	if !json.Valid(value) {
		return errors.New("invalid coordination JSON")
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE wb2api_coordination_state SET value=$3::jsonb,revision=revision+1 WHERE domain=$1 AND key=$2`, t.domain, t.key, string(value)); err != nil {
		return err
	}
	t.written = true
	t.value = append(json.RawMessage(nil), value...)
	return nil
}

// LockBindings joins the session row to a pool admission. Unlike
// Related, this row also has independent writers. Always lock the pool first.
func (t *Tx) LockBindings(owner *Store) (json.RawMessage, error) {
	if owner == nil || owner.db != t.db || owner.domain != t.domain || t.key != "pool/runtime" {
		return nil, errors.New("invalid pool and session authority")
	}
	// A new authority may not have seen any binding writes yet.
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO wb2api_coordination_state(domain,key)
		VALUES($1,'session/bindings') ON CONFLICT DO NOTHING`, t.domain); err != nil {
		return nil, err
	}
	var raw []byte
	err := t.tx.QueryRowContext(t.ctx, `SELECT value FROM wb2api_coordination_state
		WHERE domain=$1 AND key='session/bindings' FOR UPDATE`, t.domain).Scan(&raw)
	return raw, err
}

// Related records are serialized by the already-locked primary key. They
// share its commit and rollback, including when an older client rewrites only
// the primary record. Callers must reserve a distinct key for each companion.
func (t *Tx) Related(key string) (json.RawMessage, error) {
	if key == "" || key == t.key || len(key) > 500 {
		return nil, errors.New("invalid related coordination key")
	}
	var raw []byte
	err := t.tx.QueryRowContext(t.ctx, `SELECT value FROM wb2api_coordination_state WHERE domain=$1 AND key=$2`, t.domain, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}
func (t *Tx) WriteRelated(key string, value json.RawMessage) error {
	if key == "" || key == t.key || len(key) > 500 || !json.Valid(value) {
		return errors.New("invalid related coordination record")
	}
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO wb2api_coordination_state AS s(domain,key,value,revision) VALUES($1,$2,$3::jsonb,1)
        ON CONFLICT(domain,key) DO UPDATE SET value=EXCLUDED.value,revision=s.revision+1 WHERE s.value IS DISTINCT FROM EXCLUDED.value`, t.domain, key, string(value))
	return err
}

// NotifyOnCommit requests a best-effort wakeup after a successful write.
// Ordinary coordination records never need to publish their key or contents.
func (t *Tx) NotifyOnCommit() { t.notify = true }

func (t *Tx) CommitCurrent() error {
	if err := t.tx.Commit(); err != nil {
		return err
	}
	if t.written && t.notify {
		// An unavailable NOTIFY permission or a full notification queue must
		// never roll back a lease. Send an empty hint only AFTER a known commit.
		// A missed hint is covered by the authoritative fallback read.
		ctx, cancel := context.WithTimeout(t.ctx, 100*time.Millisecond)
		defer cancel()
		_, _ = t.db.ExecContext(ctx, "SELECT pg_notify($1,'')", changeChannel(t.domain))
	}
	return nil
}
func (t *Tx) Commit(value json.RawMessage) error {
	if err := t.Write(value); err != nil {
		_ = t.tx.Rollback()
		return err
	}
	return t.CommitCurrent()
}

func (s *Store) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	tx, err := s.Begin(ctx, key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	next, err := fn(tx.Value())
	if err != nil {
		return err
	}
	if next == nil {
		next = json.RawMessage("null")
	}
	return tx.Commit(next)
}

func (s *Store) View(ctx context.Context, key string) (json.RawMessage, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT value FROM wb2api_coordination_state WHERE domain=$1 AND key=$2`, s.domain, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("null"), nil
	}
	if err != nil {
		return nil, err
	}
	return append(json.RawMessage(nil), raw...), nil
}

// Snapshot is a single PostgreSQL statement snapshot, including a companion
// written by the primary row's transaction. It never creates a missing row or
// acquires the writer's row lock. Callers must reject missing/incompatible data.
type Snapshot struct {
	Value, Related json.RawMessage
	Revision       int64
	SampledAt      time.Time
}

func (s *Store) ReadSnapshot(ctx context.Context, key, related string) (Snapshot, error) {
	if strings.TrimSpace(key) == "" || len(key) > 500 || related == "" || related == key || len(related) > 500 {
		return Snapshot{}, errors.New("invalid coordination snapshot keys")
	}
	var result Snapshot
	var raw, companion []byte
	err := s.db.QueryRowContext(ctx, `SELECT p.value,p.revision,c.value,statement_timestamp()
		FROM wb2api_coordination_state p
		LEFT JOIN wb2api_coordination_state c ON c.domain=p.domain AND c.key=$3
		WHERE p.domain=$1 AND p.key=$2`, s.domain, key, related).Scan(&raw, &result.Revision, &companion, &result.SampledAt)
	if err != nil {
		return Snapshot{}, err
	}
	result.Value, result.Related = raw, companion
	return result, nil
}

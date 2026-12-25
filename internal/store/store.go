// Package store keeps virtual keys and the request log in one SQLite file.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

//go:embed schema.sql
var schema string

var ErrNotFound = errors.New("not found")

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; SQLite would serialise them anyway
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Key is a virtual key. The secret itself is never stored.
type Key struct {
	ID            int64       `json:"id"`
	Name          string      `json:"name"`
	Team          string      `json:"team,omitempty"`
	Prefix        string      `json:"key_prefix"`
	AllowedModels []string    `json:"allowed_models"` // null: all models
	RPM           int         `json:"rate_limit_rpm"` // 0: unlimited
	TPM           int         `json:"rate_limit_tpm"` // 0: unlimited
	MonthlyBudget *usd.Amount `json:"monthly_budget"` // null: unlimited
	CreatedAt     time.Time   `json:"created_at"`
	ExpiresAt     *time.Time  `json:"expires_at"`
	RevokedAt     *time.Time  `json:"revoked_at"`
}

// Usable reports whether the key is neither revoked nor expired.
func (k *Key) Usable(now time.Time) bool {
	return k.RevokedAt == nil && (k.ExpiresAt == nil || now.Before(*k.ExpiresAt))
}

func (k *Key) Allows(model string) bool {
	return k.AllowedModels == nil || slices.Contains(k.AllowedModels, model)
}

// CreateKey stores k and returns the secret, which cannot be read again.
func (s *Store) CreateKey(ctx context.Context, k *Key) (secret string, err error) {
	random := make([]byte, 32)
	rand.Read(random)
	secret = "vk-" + base64.RawURLEncoding.EncodeToString(random)
	k.Prefix = secret[:9]

	var models any
	if k.AllowedModels != nil {
		b, _ := json.Marshal(k.AllowedModels)
		models = string(b)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO virtual_keys
		(name, team, key_hash, key_prefix, allowed_models, rate_limit_rpm, rate_limit_tpm, monthly_budget_nusd, created_at, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		k.Name, k.Team, hash(secret), k.Prefix, models, k.RPM, k.TPM, k.MonthlyBudget, k.CreatedAt.UnixMilli(), millis(k.ExpiresAt))
	if err != nil {
		return "", err
	}
	k.ID, err = res.LastInsertId()
	return secret, err
}

// A plain hash is enough: the secret is 256 random bits, not a password.
func hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

const keyColumns = `id, name, team, key_prefix, allowed_models, rate_limit_rpm, rate_limit_tpm,
	monthly_budget_nusd, created_at, expires_at, revoked_at FROM virtual_keys`

func scanKey(row interface{ Scan(...any) error }) (*Key, error) {
	var (
		k                        Key
		models                   sql.NullString
		budget, expires, revoked sql.NullInt64
		created                  int64
	)
	err := row.Scan(&k.ID, &k.Name, &k.Team, &k.Prefix, &models, &k.RPM, &k.TPM, &budget, &created, &expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if models.Valid {
		if err := json.Unmarshal([]byte(models.String), &k.AllowedModels); err != nil {
			return nil, fmt.Errorf("allowed_models of key %d: %w", k.ID, err)
		}
	}
	if budget.Valid {
		k.MonthlyBudget = (*usd.Amount)(&budget.Int64)
	}
	k.CreatedAt, k.ExpiresAt, k.RevokedAt = time.UnixMilli(created).UTC(), moment(expires), moment(revoked)
	return &k, nil
}

// KeyBySecret finds the key also when it is revoked or expired; see Usable.
func (s *Store) KeyBySecret(ctx context.Context, secret string) (*Key, error) {
	return scanKey(s.db.QueryRowContext(ctx, `SELECT `+keyColumns+` WHERE key_hash = ?`, hash(secret)))
}

func (s *Store) Keys(ctx context.Context) ([]*Key, error) {
	return collect(ctx, s.db, scanKey, `SELECT `+keyColumns+` ORDER BY id`)
}

// RevokeKey is final. The row stays because the request log points to it.
func (s *Store) RevokeKey(ctx context.Context, id int64, at time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE virtual_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, at.UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Entry is one line of the request log. It holds no prompt and no answer.
type Entry struct {
	KeyID            int64
	Provider, Model  string
	PromptTokens     int
	CompletionTokens int
	Cost             *usd.Amount // nil: the route has no price
	Estimated        bool        // the provider reported no usage
	Cached, Streamed bool
	Status           int
	Error            string // our error code, never the provider's text
	At               time.Time
	Latency          time.Duration
}

func (s *Store) Log(ctx context.Context, e Entry) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO request_logs
		(key_id, provider, model, prompt_tokens, completion_tokens, cost_nusd, estimated, cached, streamed, status_code, error, requested_at, latency_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.KeyID, e.Provider, e.Model, e.PromptTokens, e.CompletionTokens, e.Cost, e.Estimated, e.Cached, e.Streamed,
		e.Status, e.Error, e.At.UnixMilli(), e.Latency.Milliseconds())
	return err
}

// Spent adds up what a key has cost since a point in time.
func (s *Store) Spent(ctx context.Context, keyID int64, since time.Time) (sum usd.Amount, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(cost_nusd), 0) FROM request_logs WHERE key_id = ? AND requested_at >= ?`,
		keyID, since.UnixMilli()).Scan(&sum)
	return sum, err
}

// Usage sums the log per key and model.
type Usage struct {
	KeyID            int64      `json:"key_id"`
	KeyName          string     `json:"key_name"`
	Model            string     `json:"model"`
	Requests         int        `json:"requests"`
	Errors           int        `json:"errors"`
	CacheHits        int        `json:"cache_hits"`
	PromptTokens     int64      `json:"prompt_tokens"`
	CompletionTokens int64      `json:"completion_tokens"`
	Cost             usd.Amount `json:"cost_usd"`
	Unpriced         int        `json:"unpriced_requests"` // not part of cost_usd
	Estimated        int        `json:"estimated_requests"`
}

// UsageBetween reports [from, to); keyID 0 means every key.
func (s *Store) UsageBetween(ctx context.Context, keyID int64, from, to time.Time) ([]Usage, error) {
	return collect(ctx, s.db, func(row interface{ Scan(...any) error }) (u Usage, err error) {
		err = row.Scan(&u.KeyID, &u.KeyName, &u.Model, &u.Requests, &u.Errors, &u.CacheHits,
			&u.PromptTokens, &u.CompletionTokens, &u.Cost, &u.Unpriced, &u.Estimated)
		return u, err
	}, `SELECT l.key_id, k.name, l.model, COUNT(*), SUM(l.status_code >= 400), SUM(l.cached),
			SUM(l.prompt_tokens), SUM(l.completion_tokens), COALESCE(SUM(l.cost_nusd), 0),
			SUM(l.cost_nusd IS NULL), SUM(l.estimated)
		FROM request_logs l JOIN virtual_keys k ON k.id = l.key_id
		WHERE (? = 0 OR l.key_id = ?) AND l.requested_at >= ? AND l.requested_at < ?
		GROUP BY l.key_id, l.model ORDER BY l.key_id, l.model`,
		keyID, keyID, from.UnixMilli(), to.UnixMilli())
}

func collect[T any](ctx context.Context, db *sql.DB, scan func(interface{ Scan(...any) error }) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func millis(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func moment(ms sql.NullInt64) *time.Time {
	if !ms.Valid {
		return nil
	}
	t := time.UnixMilli(ms.Int64).UTC()
	return &t
}

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

// ErrOptionLockBusy is returned when a DB-backed lease lock is held by another caller until timeout.
var ErrOptionLockBusy = errors.New("lock is currently held by another operation")

type optionLockLease struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// AcquireOptionLock acquires a portable, non-transactional lease lock stored as a unique row
// in site_options (works across SQLite, MySQL, PostgreSQL, and libSQL/D1 without interactive transactions).
func (d *DB) AcquireOptionLock(ctx context.Context, lockKey string, timeout, staleAfter time.Duration) (func(), error) {
	if d == nil {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	lockKey = strings.TrimSpace(lockKey)
	if lockKey == "" {
		return nil, errors.New("lock key is required")
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if staleAfter <= 0 {
		staleAfter = 2 * time.Minute
	}

	deadline := time.Now().Add(timeout)
	for {
		now := time.Now().UTC()
		lease := optionLockLease{
			Token:     core.NewID(),
			ExpiresAt: now.Add(staleAfter).Format(time.RFC3339Nano),
		}
		rawLease, err := json.Marshal(lease)
		if err != nil {
			return nil, fmt.Errorf("encode lock lease: %w", err)
		}
		leaseStr := string(rawLease)
		nowStr := now.Format(time.RFC3339)

		res, err := d.ExecContext(ctx, `
			INSERT INTO site_options (key_name, value, group_name, updated_at)
			VALUES (?, ?, 'lock', ?)
			ON CONFLICT(key_name) DO NOTHING
		`, lockKey, leaseStr, nowStr)
		if err != nil {
			return nil, fmt.Errorf("acquire lock %q: %w", lockKey, err)
		}
		if n, raErr := res.RowsAffected(); raErr == nil && n == 1 {
			return d.releaseOptionLockFunc(lockKey, leaseStr), nil
		}

		// Lock row exists: inspect expiration and atomically take over if stale.
		var curRaw string
		qErr := d.QueryRowContext(ctx, `SELECT value FROM site_options WHERE key_name = ? LIMIT 1`, lockKey).Scan(&curRaw)
		if errors.Is(qErr, sql.ErrNoRows) {
			continue
		}
		if qErr != nil {
			return nil, fmt.Errorf("inspect lock %q: %w", lockKey, qErr)
		}
		if isOptionLockExpired(curRaw, now) {
			takeRes, takeErr := d.ExecContext(ctx, `
				UPDATE site_options
				SET value = ?, updated_at = ?
				WHERE key_name = ? AND value = ?
			`, leaseStr, nowStr, lockKey, curRaw)
			if takeErr != nil {
				return nil, fmt.Errorf("take over stale lock %q: %w", lockKey, takeErr)
			}
			if n, raErr := takeRes.RowsAffected(); raErr == nil && n == 1 {
				return d.releaseOptionLockFunc(lockKey, leaseStr), nil
			}
			continue
		}

		if time.Now().After(deadline) {
			return nil, ErrOptionLockBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (d *DB) releaseOptionLockFunc(lockKey, leaseStr string) func() {
	return func() {
		if _, err := d.ExecContext(context.Background(),
			`DELETE FROM site_options WHERE key_name = ? AND value = ?`,
			lockKey, leaseStr,
		); err != nil {
			slog.Debug("release db option lock failed", "key", lockKey, "err", err)
		}
	}
}

func isOptionLockExpired(raw string, now time.Time) bool {
	var cur optionLockLease
	if err := json.Unmarshal([]byte(raw), &cur); err != nil {
		return true
	}
	exp, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(cur.ExpiresAt))
	if err != nil {
		return true
	}
	return !exp.After(now)
}

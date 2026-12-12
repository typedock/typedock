package plugin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

const (
	MaxKVKeyBytes      = 255
	MaxKVValueBytes    = 64 * 1024 // 64 KiB per key
	MaxKVKeysPerPlugin = 10000     // hard per-plugin key cap against unbounded DB growth
	DefaultKVLimit     = 100
	MaxKVListLimit     = 500
)

// KVEntry represents a single key-value item owned by a plugin.
type KVEntry struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	UpdatedAt string `json:"updated_at"`
}

// KVListOptions controls prefix filtering, sorting, cursor pagination, and caps for ListWithOptions.
type KVListOptions struct {
	Prefix  string
	Limit   int
	Reverse bool
	Cursor  string
}

// PluginKV provides a strictly parameterized, per-plugin isolated key-value store
// backed by the `plugin_kv` table. It replaces raw plugin SQL access so plugins can
// persist data safely without any possibility of SQL injection or cross-table access.
type PluginKV struct {
	db   *db.DB
	slug string
}

// NewPluginKV creates a scoped KV store for pluginSlug.
func NewPluginKV(database *db.DB, pluginSlug string) *PluginKV {
	return &PluginKV{
		db:   database,
		slug: strings.TrimSpace(pluginSlug),
	}
}

func (kv *PluginKV) validateKey(key string) error {
	if kv == nil || kv.db == nil {
		return errors.New("plugin kv store is not initialized")
	}
	if kv.slug == "" {
		return errors.New("plugin slug is required")
	}
	if key == "" {
		return errors.New("kv key is required")
	}
	if len(key) > MaxKVKeyBytes {
		return fmt.Errorf("kv key exceeds %d bytes", MaxKVKeyBytes)
	}
	if strings.ContainsRune(key, '\x00') {
		return errors.New("kv key contains invalid null byte")
	}
	return nil
}

// Get retrieves the value stored under key for this plugin.
func (kv *PluginKV) Get(ctx context.Context, key string) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := kv.validateKey(key); err != nil {
		return "", false, err
	}
	var val string
	err := kv.db.QueryRowContext(
		ctx,
		`SELECT v FROM plugin_kv WHERE plugin_slug = ? AND k = ? LIMIT 1`,
		kv.slug, key,
	).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// Set creates or updates key with value for this plugin.
func (kv *PluginKV) Set(ctx context.Context, key, value string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := kv.validateKey(key); err != nil {
		return err
	}
	if len(value) > MaxKVValueBytes {
		return fmt.Errorf("kv value exceeds %d bytes", MaxKVValueBytes)
	}
	now := core.NowUTC()
	res, err := kv.db.ExecContext(
		ctx,
		`UPDATE plugin_kv SET v = ?, updated_at = ? WHERE plugin_slug = ? AND k = ?`,
		value, now, kv.slug, key,
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return nil
	}

	var keyCount int
	if err := kv.db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM plugin_kv WHERE plugin_slug = ?`,
		kv.slug,
	).Scan(&keyCount); err != nil {
		return err
	}
	if keyCount >= MaxKVKeysPerPlugin {
		return fmt.Errorf("plugin kv limit exceeded (%d keys)", MaxKVKeysPerPlugin)
	}

	_, err = kv.db.ExecContext(
		ctx,
		`INSERT INTO plugin_kv (plugin_slug, k, v, updated_at) VALUES (?, ?, ?, ?)`,
		kv.slug, key, value, now,
	)
	if err != nil {
		// Only retry with UPDATE when INSERT failed due to a genuine duplicate-key race.
		if !isDuplicateKeyError(err) {
			return err
		}
		updRes, updErr := kv.db.ExecContext(
			ctx,
			`UPDATE plugin_kv SET v = ?, updated_at = ? WHERE plugin_slug = ? AND k = ?`,
			value, now, kv.slug, key,
		)
		if updErr != nil {
			return updErr
		}
		if n, raErr := updRes.RowsAffected(); raErr == nil && n > 0 {
			return nil
		}
		// MySQL may report 0 affected rows when the concurrent insert already stored
		// the exact same value and timestamp; confirm persistence explicitly.
		var persisted string
		if checkErr := kv.db.QueryRowContext(
			ctx,
			`SELECT v FROM plugin_kv WHERE plugin_slug = ? AND k = ? LIMIT 1`,
			kv.slug, key,
		).Scan(&persisted); checkErr == nil && persisted == value {
			return nil
		}
		return err
	}
	return nil
}

// isDuplicateKeyError reports whether err represents a unique / primary-key conflict
// across SQLite, libSQL, PostgreSQL, and MySQL drivers.
func isDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "primary key constraint failed") ||
		strings.Contains(msg, "duplicate key value violates unique constraint") ||
		strings.Contains(msg, "sqlstate 23505") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "error 1062")
}

// Delete removes key from this plugin's namespace and reports whether a row was deleted.
func (kv *PluginKV) Delete(ctx context.Context, key string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := kv.validateKey(key); err != nil {
		return false, err
	}
	res, err := kv.db.ExecContext(
		ctx,
		`DELETE FROM plugin_kv WHERE plugin_slug = ? AND k = ?`,
		kv.slug, key,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// List returns entries in this plugin's namespace whose keys start with prefix.
func (kv *PluginKV) List(ctx context.Context, prefix string, limit int) ([]KVEntry, error) {
	return kv.ListWithOptions(ctx, KVListOptions{
		Prefix: prefix,
		Limit:  limit,
	})
}

// ListWithOptions returns bounded, cursor-paginated entries in this plugin's namespace.
func (kv *PluginKV) ListWithOptions(ctx context.Context, opts KVListOptions) ([]KVEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if kv == nil || kv.db == nil || kv.slug == "" {
		return nil, errors.New("plugin kv store is not initialized")
	}
	if strings.ContainsRune(opts.Prefix, '\x00') || strings.ContainsRune(opts.Cursor, '\x00') {
		return nil, errors.New("kv list options contain invalid null byte")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultKVLimit
	}
	if limit > MaxKVListLimit {
		limit = MaxKVListLimit
	}

	conds := []string{"plugin_slug = ?"}
	args := []any{kv.slug}

	if opts.Prefix != "" {
		conds = append(conds, `k LIKE ? ESCAPE '!'`)
		args = append(args, escapeLikePrefix(opts.Prefix)+"%")
	}
	if opts.Cursor != "" {
		if opts.Reverse {
			conds = append(conds, "k < ?")
		} else {
			conds = append(conds, "k > ?")
		}
		args = append(args, opts.Cursor)
	}

	orderDir := "ASC"
	if opts.Reverse {
		orderDir = "DESC"
	}
	args = append(args, limit)

	query := "SELECT k, v, updated_at FROM plugin_kv WHERE " + strings.Join(conds, " AND ") + " ORDER BY k " + orderDir + " LIMIT ?"
	rows, err := kv.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Debug("close plugin_kv rows failed", "plugin", kv.slug, "err", closeErr)
		}
	}()

	out := make([]KVEntry, 0)
	for rows.Next() {
		var e KVEntry
		if err := rows.Scan(&e.Key, &e.Value, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func escapeLikePrefix(s string) string {
	s = strings.ReplaceAll(s, `!`, `!!`)
	s = strings.ReplaceAll(s, `%`, `!%`)
	s = strings.ReplaceAll(s, `_`, `!_`)
	return s
}

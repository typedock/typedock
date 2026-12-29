package content

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

const defaultSiteCacheTTL = 2 * time.Second

// SiteService reads and writes JSON-encoded options in `site_options`
// with a short-lived, generation-checked in-memory snapshot cache.
type SiteService struct {
	db       *db.DB
	cacheTTL time.Duration

	mu         sync.RWMutex
	rawCache   map[string]string
	cacheGen   uint64
	cacheValid bool
	loadedAt   time.Time

	publicLocales    []PublicLocale
	publicLocalesGen uint64
	publicLocalesAt  time.Time
}

func NewSiteService(database *db.DB) *SiteService {
	return &SiteService{
		db:       database,
		cacheTTL: defaultSiteCacheTTL,
	}
}

// Generation exposes the site-options mutation generation for caches that derive
// URLs or locale behavior from site settings.
func (s *SiteService) Generation() uint64 {
	if s == nil || s.db == nil {
		return 0
	}
	return s.db.SiteOptionsGen()
}

// InvalidateCache clears the in-process site_options cache so the next read queries the database.
func (s *SiteService) InvalidateCache() {
	s.mu.Lock()
	s.cacheValid = false
	s.rawCache = nil
	s.publicLocales = nil
	s.mu.Unlock()
}

func (s *SiteService) loadSnapshot() (map[string]string, error) {
	return s.loadSnapshotContext(context.Background())
}

func (s *SiteService) loadSnapshotContext(ctx context.Context) (snap map[string]string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return map[string]string{}, nil
	}
	curGen := s.db.SiteOptionsGen()
	ttl := s.cacheTTL
	if ttl <= 0 {
		ttl = defaultSiteCacheTTL
	}

	s.mu.RLock()
	if s.cacheValid && s.cacheGen == curGen && time.Since(s.loadedAt) < ttl {
		cached := s.rawCache
		s.mu.RUnlock()
		return cached, nil
	}
	s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, `SELECT key_name, value FROM site_options`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	snap = make(map[string]string)
	for rows.Next() {
		var k string
		var raw sql.NullString
		if err = rows.Scan(&k, &raw); err != nil {
			return nil, err
		}
		if raw.Valid {
			snap[k] = raw.String
		} else {
			snap[k] = ""
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	// Only publish the snapshot if no concurrent write bumped the generation mid-query.
	if s.db.SiteOptionsGen() == curGen {
		s.mu.Lock()
		s.rawCache = snap
		s.cacheGen = curGen
		s.cacheValid = true
		s.loadedAt = time.Now()
		s.mu.Unlock()
	}
	return snap, nil
}

func (s *SiteService) GetRaw(key string) (string, bool, error) {
	return s.GetRawContext(context.Background(), key)
}

func (s *SiteService) GetRawContext(ctx context.Context, key string) (string, bool, error) {
	snap, err := s.loadSnapshotContext(ctx)
	if err != nil {
		return "", false, err
	}
	val, ok := snap[key]
	if !ok {
		return "", false, nil
	}
	return val, true, nil
}

func decodeOptionValue(raw string) any {
	var out any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return raw
	}
	return out
}

func (s *SiteService) Get(key string) (any, bool) {
	return s.GetContext(context.Background(), key)
}

func (s *SiteService) GetContext(ctx context.Context, key string) (any, bool) {
	raw, ok, err := s.GetRawContext(ctx, key)
	if err != nil || !ok || raw == "" {
		return nil, false
	}
	return decodeOptionValue(raw), true
}

func optionString(snap map[string]string, key, def string) string {
	raw, ok := snap[key]
	if !ok || raw == "" {
		return def
	}
	v := decodeOptionValue(raw)
	if v == nil {
		return def
	}
	switch x := v.(type) {
	case string:
		if x == "" {
			return def
		}
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return def
	}
}

func optionInt(snap map[string]string, key string, def int) int {
	raw, ok := snap[key]
	if !ok || raw == "" {
		return def
	}
	v := decodeOptionValue(raw)
	if v == nil {
		return def
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

func (s *SiteService) GetString(key, def string) string {
	snap, err := s.loadSnapshot()
	if err != nil {
		return def
	}
	return optionString(snap, key, def)
}

func (s *SiteService) GetInt(key string, def int) int {
	snap, err := s.loadSnapshot()
	if err != nil {
		return def
	}
	return optionInt(snap, key, def)
}

func (s *SiteService) GetBool(key string, def bool) bool {
	v, ok := s.Get(key)
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "1" || strings.EqualFold(x, "true")
	case float64:
		return x != 0
	}
	return def
}

func (s *SiteService) GetMap(key string) map[string]any {
	v, ok := s.Get(key)
	if !ok || v == nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

const upsertSiteOptionSQL = `
		INSERT INTO site_options (key_name, value, group_name, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key_name) DO UPDATE SET value = excluded.value, group_name = excluded.group_name, updated_at = excluded.updated_at
	`

func (s *SiteService) Set(key string, value any, group string) error {
	return s.SetContext(context.Background(), key, value, group)
}

func (s *SiteService) SetContext(ctx context.Context, key string, value any, group string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.validatePublicRouting([]Option{{Key: key, Value: value}}); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, upsertSiteOptionSQL, key, string(raw), group, core.NowUTC())
	if err == nil {
		s.db.BumpSiteOptionsGen()
		s.InvalidateCache()
	}
	return err
}

// CompareAndSwapOption atomically inserts (when existed=false) or updates (when existed=true and
// current value equals expectedRaw) a single site_options row. Returns (true, nil) on swap,
// (false, nil) on concurrent modification so callers can reload and retry.
func (s *SiteService) CompareAndSwapOption(ctx context.Context, key, group, expectedRaw string, existed bool, newValue any) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("site service is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.validatePublicRouting([]Option{{Key: key, Value: newValue}}); err != nil {
		return false, err
	}
	raw, err := json.Marshal(newValue)
	if err != nil {
		return false, err
	}
	now := core.NowUTC()
	var res sql.Result
	if !existed {
		res, err = s.db.ExecContext(ctx, `
			INSERT INTO site_options (key_name, value, group_name, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(key_name) DO NOTHING
		`, key, string(raw), group, now)
	} else {
		res, err = s.db.ExecContext(ctx, `
			UPDATE site_options
			SET value = ?, group_name = ?, updated_at = ?
			WHERE key_name = ? AND value = ?
		`, string(raw), group, now, key, expectedRaw)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		s.InvalidateCache()
		return false, nil
	}
	s.db.BumpSiteOptionsGen()
	s.InvalidateCache()
	return true, nil
}

// DeleteOption removes a single key from site_options.
func (s *SiteService) DeleteOption(ctx context.Context, key string) error {
	if s == nil || s.db == nil {
		return errors.New("site service is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM site_options WHERE key_name = ?`, key); err != nil {
		return err
	}
	s.db.BumpSiteOptionsGen()
	s.InvalidateCache()
	return nil
}

// ListRawByPrefixContext queries site_options directly (bypassing in-memory cache) for all keys
// matching prefix.
func (s *SiteService) ListRawByPrefixContext(ctx context.Context, prefix string) (out map[string]string, err error) {
	if s == nil || s.db == nil {
		return map[string]string{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	esc := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(prefix) + "%"
	rows, err := s.db.QueryContext(ctx, `SELECT key_name, value FROM site_options WHERE key_name LIKE ? ESCAPE '!'`, esc)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	out = make(map[string]string)
	for rows.Next() {
		var k string
		var raw sql.NullString
		if scanErr := rows.Scan(&k, &raw); scanErr != nil {
			return nil, scanErr
		}
		if raw.Valid {
			out[k] = raw.String
		}
	}
	return out, rows.Err()
}

// Option is one key/value pair written by SetMany.
type Option struct {
	Key   string
	Value any
}

// SetMany saves every option in one transaction: either all of them are stored or none is.
// Settings forms use it so a failed write is reported instead of a partial "saved".
func (s *SiteService) SetMany(group string, opts []Option) (err error) {
	if len(opts) == 0 {
		return nil
	}
	if err := s.validatePublicRouting(opts); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	now := core.NowUTC()
	for _, o := range opts {
		raw, mErr := json.Marshal(o.Value)
		if mErr != nil {
			return fmt.Errorf("encode %s: %w", o.Key, mErr)
		}
		if _, xErr := tx.Exec(upsertSiteOptionSQL, o.Key, string(raw), group, now); xErr != nil {
			return fmt.Errorf("save %s: %w", o.Key, xErr)
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.db.BumpSiteOptionsGen()
	s.InvalidateCache()
	return nil
}

func (s *SiteService) All() map[string]any {
	snap, err := s.loadSnapshot()
	if err != nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(snap))
	for k, raw := range snap {
		if raw != "" {
			out[k] = decodeOptionValue(raw)
		}
	}
	return out
}

// SiteInfo is a convenient summary passed to themes and admin layouts.
type SiteInfo struct {
	Name              string
	Description       string
	Language          string
	AdminLocale       string
	Timezone          string
	ActiveTheme       string
	HomeMode          string
	HomePageID        string
	PostsArchiveSlug  string
	PostsArchiveLabel string
	PostPermalinkMode string
	PostsPerPage      int
	FaviconMediaID    string
	FaviconURL        string
	EmbedAllowedHosts string
}

func (s *SiteService) Info() SiteInfo {
	snap, err := s.loadSnapshot()
	if err != nil {
		snap = map[string]string{}
	}
	slug := strings.Trim(optionString(snap, "site.posts_archive_slug", "posts"), "/")
	if slug == "" {
		slug = "posts"
	}
	ppp := optionInt(snap, "site.posts_per_page", 10)
	if ppp <= 0 || ppp > 100 {
		ppp = 10
	}
	lang := optionString(snap, "site.language", "en")
	defaultTZ := "UTC"
	if lang == "ja" {
		defaultTZ = "Asia/Tokyo"
	}
	tz := optionString(snap, "site.timezone", defaultTZ)
	adminLocale := strings.TrimSpace(optionString(snap, "site.admin_locale", "auto"))
	if adminLocale == "" {
		adminLocale = "auto"
	}
	return SiteInfo{
		Name:              optionString(snap, "site.name", "TypeDock"),
		Description:       optionString(snap, "site.description", ""),
		Language:          lang,
		AdminLocale:       adminLocale,
		Timezone:          tz,
		ActiveTheme:       optionString(snap, "theme.active", "default"),
		HomeMode:          optionString(snap, "site.home_mode", "archive"),
		HomePageID:        optionString(snap, "site.home_page_id", ""),
		PostsArchiveSlug:  slug,
		PostsArchiveLabel: optionString(snap, "site.posts_archive_label", "Posts"),
		PostPermalinkMode: NormalizePermalinkMode(optionString(snap, "site.post_permalink_mode", PermalinkModeArchive)),
		PostsPerPage:      ppp,
		FaviconMediaID:    optionString(snap, "site.favicon_media_id", ""),
		FaviconURL:        optionString(snap, "site.favicon_url", ""),
		EmbedAllowedHosts: optionString(snap, "content.embed_allowed_hosts", ""),
	}
}

// BumpSyncGen advances a cross-instance generation token stored in site_options
// (e.g. "content", "packages", "external") so sibling stateless instances invalidate caches promptly.
func (s *SiteService) BumpSyncGen(kind string) {
	if s == nil || s.db == nil || strings.TrimSpace(kind) == "" {
		return
	}
	key := "sync." + strings.TrimSpace(kind) + "_gen"
	if err := s.Set(key, core.NewID(), "sync"); err != nil {
		slog.Warn("bump sync generation failed", "key", key, "err", err)
	}
}

// SyncGen returns the current cross-instance generation token for kind from the short-lived site_options snapshot.
func (s *SiteService) SyncGen(kind string) string {
	if s == nil || s.db == nil || strings.TrimSpace(kind) == "" {
		return ""
	}
	return s.GetString("sync."+strings.TrimSpace(kind)+"_gen", "")
}

// SyncGenFresh queries the database directly for the latest cross-instance generation token,
// bypassing the short-lived site_options cache (used for admin preview and immediate checks).
func (s *SiteService) SyncGenFresh(kind string) string {
	if s == nil || s.db == nil || strings.TrimSpace(kind) == "" {
		return ""
	}
	var raw sql.NullString
	err := s.db.QueryRow(`SELECT value FROM site_options WHERE key_name = ? LIMIT 1`, "sync."+strings.TrimSpace(kind)+"_gen").Scan(&raw)
	if err != nil || !raw.Valid || raw.String == "" {
		return ""
	}
	if decoded, ok := decodeOptionValue(raw.String).(string); ok {
		return decoded
	}
	return strings.Trim(raw.String, `"`)
}

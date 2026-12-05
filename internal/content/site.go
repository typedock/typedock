package content

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// SiteService reads and writes JSON-encoded options in `site_options`.
type SiteService struct {
	db *db.DB
}

func NewSiteService(database *db.DB) *SiteService {
	return &SiteService{db: database}
}

func (s *SiteService) GetRaw(key string) (string, bool, error) {
	var val sql.NullString
	err := s.db.QueryRow(`SELECT value FROM site_options WHERE key_name = ? LIMIT 1`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val.String, true, nil
}

func (s *SiteService) Get(key string) (any, bool) {
	raw, ok, err := s.GetRaw(key)
	if err != nil || !ok || raw == "" {
		return nil, false
	}
	var out any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return raw, true
	}
	return out, true
}

func (s *SiteService) GetString(key, def string) string {
	v, ok := s.Get(key)
	if !ok || v == nil {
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

func (s *SiteService) GetInt(key string, def int) int {
	v, ok := s.Get(key)
	if !ok || v == nil {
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

func (s *SiteService) Set(key string, value any, group string) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	now := core.NowUTC()
	_, err = s.db.Exec(`
		INSERT INTO site_options (key_name, value, group_name, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key_name) DO UPDATE SET value = excluded.value, group_name = excluded.group_name, updated_at = excluded.updated_at
	`, key, string(raw), group, now)
	return err
}

func (s *SiteService) All() map[string]any {
	rows, err := s.db.Query(`SELECT key_name, value FROM site_options`)
	if err != nil {
		return map[string]any{}
	}
	defer rows.Close()
	out := map[string]any{}
	for rows.Next() {
		var k string
		var raw sql.NullString
		if err := rows.Scan(&k, &raw); err == nil {
			if raw.Valid && raw.String != "" {
				var v any
				if json.Unmarshal([]byte(raw.String), &v) == nil {
					out[k] = v
				} else {
					out[k] = raw.String
				}
			}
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
}

func (s *SiteService) Info() SiteInfo {
	slug := strings.Trim(s.GetString("site.posts_archive_slug", "posts"), "/")
	if slug == "" {
		slug = "posts"
	}
	ppp := s.GetInt("site.posts_per_page", 10)
	if ppp <= 0 || ppp > 100 {
		ppp = 10
	}
	lang := s.GetString("site.language", "en")
	defaultTZ := "UTC"
	if lang == "ja" {
		defaultTZ = "Asia/Tokyo"
	}
	tz := s.GetString("site.timezone", defaultTZ)
	adminLocale := strings.TrimSpace(s.GetString("site.admin_locale", "auto"))
	if adminLocale == "" {
		adminLocale = "auto"
	}
	return SiteInfo{
		Name:              s.GetString("site.name", "TypeDock"),
		Description:       s.GetString("site.description", ""),
		Language:          lang,
		AdminLocale:       adminLocale,
		Timezone:          tz,
		ActiveTheme:       s.GetString("theme.active", "default"),
		HomeMode:          s.GetString("site.home_mode", "archive"),
		HomePageID:        s.GetString("site.home_page_id", ""),
		PostsArchiveSlug:  slug,
		PostsArchiveLabel: s.GetString("site.posts_archive_label", "Posts"),
		PostPermalinkMode: NormalizePermalinkMode(s.GetString("site.post_permalink_mode", PermalinkModeArchive)),
		PostsPerPage:      ppp,
		FaviconMediaID:    s.GetString("site.favicon_media_id", ""),
		FaviconURL:        s.GetString("site.favicon_url", ""),
	}
}

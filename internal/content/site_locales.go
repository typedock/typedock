package content

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
)

const (
	MissingTranslationModeOption = "i18n.missing_translation_mode"
	MissingTranslationNotFound   = "404"
	MissingTranslationFallback   = "fallback"
)

// PublicLocale is a configured language for the public website.
type PublicLocale struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	Active bool   `json:"-"`
}

// PublicLocales returns the enabled languages in display order.
func (s *SiteService) PublicLocales() ([]PublicLocale, error) {
	gen := s.db.SiteOptionsGen()
	s.mu.RLock()
	if s.publicLocales != nil && s.publicLocalesGen == gen && time.Since(s.publicLocalesAt) < defaultSiteCacheTTL {
		locales := slices.Clone(s.publicLocales)
		s.mu.RUnlock()
		return locales, nil
	}
	s.mu.RUnlock()

	locales, err := s.listPublicLocales(true)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if gen == s.db.SiteOptionsGen() {
		s.publicLocales = slices.Clone(locales)
		s.publicLocalesGen = gen
		s.publicLocalesAt = time.Now()
	}
	s.mu.Unlock()
	return locales, nil
}

func (s *SiteService) ConfiguredLocales() ([]PublicLocale, error) {
	return s.listPublicLocales(false)
}

func (s *SiteService) listPublicLocales(activeOnly bool) (_ []PublicLocale, err error) {
	query := `SELECT code, name, is_active FROM locales`
	if activeOnly {
		query += ` WHERE is_active = 1`
	}
	rows, err := s.db.Query(query + ` ORDER BY sort_order, code`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	locales := []PublicLocale{}
	for rows.Next() {
		var locale PublicLocale
		var flag int
		if err := rows.Scan(&locale.Code, &locale.Name, &flag); err != nil {
			return nil, err
		}
		locale.Active = flag == 1
		locales = append(locales, locale)
	}
	return locales, rows.Err()
}

// ResolveContentLocale resolves a requested public language or the site default.
func (s *SiteService) ResolveContentLocale(locale string) (string, error) {
	return resolveContentLocale(s.db, locale)
}

// IsReservedPublicPrefix reports whether the path is reserved by the CMS.
func IsReservedPublicPrefix(segment string) bool {
	switch strings.ToLower(segment) {
	case "_reader", "embed", "embeds", "favicon.ico", "favicon.svg", "feed.xml", "rss.xml", "sitemap-sources.xml":
		return true
	default:
		return IsReservedRootSlug(segment)
	}
}

// ValidPublicLocale checks the language syntax and the limit of the content schema.
func ValidPublicLocale(code string) bool {
	return code != "" && code == i18n.Normalize(code) && len(code) <= 10
}

// SharedPublicPath identifies application endpoints without language variants.
func SharedPublicPath(path string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	first, _, _ = strings.Cut(first, "?")
	switch first {
	case "admin", "api", "_reader", "themes", "uploads", "embeds", "healthz",
		"favicon.ico", "favicon.svg", "robots.txt", "sitemap.xml", "sitemap-pages.xml",
		"sitemap-posts.xml", "sitemap-taxonomies.xml", "sitemap-sources.xml":
		return true
	default:
		return false
	}
}

// LocalizedPath adds a language prefix to a site-relative public path.
func LocalizedPath(path, locale, defaultLocale string) string {
	if locale == "" || locale == defaultLocale || defaultLocale == "" ||
		strings.HasPrefix(path, "//") || strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		return path
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if SharedPublicPath(path) {
		return path
	}
	return "/" + locale + path
}

// SetPublicLocale names and enables an additional public language.
func (s *SiteService) SetPublicLocale(code, name string, active bool) error {
	code = i18n.Normalize(code)
	name = strings.TrimSpace(name)
	if !ValidPublicLocale(code) || len([]rune(name)) > 100 {
		return errors.New("invalid public language code or name")
	}
	info := s.Info()
	if code == info.Language {
		return errors.New("the default public language cannot be changed here")
	}
	flag := 0
	if active {
		if err := s.checkLocaleCollision(code, info.PostsArchiveSlug, info.PostPermalinkMode); err != nil {
			return err
		}
		flag = 1
	}
	if name == "" {
		name = code
	}
	if _, err := s.db.Exec(`
		INSERT INTO locales (code, name, is_active, is_default, sort_order, created_at)
		VALUES (?, ?, ?, 0, 100, ?)
		ON CONFLICT(code) DO UPDATE SET name = excluded.name, is_active = excluded.is_active
	`, code, name, flag, core.NowUTC()); err != nil {
		return err
	}
	s.db.BumpSiteOptionsGen()
	return nil
}

func (s *SiteService) checkLocaleCollision(locale, archiveSlug, mode string) error {
	if IsReservedPublicPrefix(locale) || locale == "posts" || locale == strings.ToLower(archiveSlug) {
		return fmt.Errorf("language %q conflicts with a reserved site route", locale)
	}
	paths := []struct {
		query, kind string
		args        []any
	}{
		{`SELECT slug FROM posts WHERE post_type = 'page' AND (LOWER(slug) = ? OR LOWER(slug) LIKE ?) LIMIT 1`,
			"page", []any{locale, locale + "/%"}},
		{`SELECT mount_path FROM external_sources WHERE LOWER(mount_path) = ? OR LOWER(mount_path) LIKE ? LIMIT 1`,
			"external source", []any{"/" + locale, "/" + locale + "/%"}},
	}
	if mode == PermalinkModeCategory {
		paths = append(paths, struct {
			query, kind string
			args        []any
		}{
			`SELECT slug FROM categories WHERE LOWER(slug) = ? LIMIT 1`, "category", []any{locale},
		})
	}
	for _, check := range paths {
		var path string
		err := s.db.QueryRow(check.query, check.args...).Scan(&path)
		if err == nil {
			return fmt.Errorf("language %q conflicts with %s %q", locale, check.kind, path)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s *SiteService) validatePublicRouting(opts []Option) error {
	routingChanged := false
	for _, option := range opts {
		switch option.Key {
		case "site.language", "site.posts_archive_slug", "site.post_permalink_mode", "site.home_page_id":
			routingChanged = true
		}
	}
	if !routingChanged {
		return nil
	}
	info := s.Info()
	archive, mode := info.PostsArchiveSlug, info.PostPermalinkMode
	for _, option := range opts {
		switch option.Key {
		case "site.language":
			if value, ok := option.Value.(string); !ok || i18n.Normalize(value) != info.Language {
				return errors.New("the default public language can only be selected during setup")
			}
		case "site.home_page_id":
			id, ok := option.Value.(string)
			if !ok {
				return errors.New("invalid homepage ID")
			}
			if id == "" {
				continue
			}
			var valid int
			err := s.db.QueryRow(`SELECT 1 FROM posts WHERE id = ? AND post_type = 'page' AND status = 'published' AND locale = ?`, id, info.Language).Scan(&valid)
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("the homepage must be a published page in the default language")
			}
			if err != nil {
				return err
			}
		case "site.posts_archive_slug":
			if value, ok := option.Value.(string); ok {
				archive = value
			}
		case "site.post_permalink_mode":
			if value, ok := option.Value.(string); ok {
				mode = NormalizePermalinkMode(value)
			}
		}
	}
	if archive == info.PostsArchiveSlug && mode == info.PostPermalinkMode {
		return nil
	}
	locales, err := s.PublicLocales()
	if err != nil {
		return err
	}
	for _, locale := range locales {
		if locale.Code != info.Language {
			if err := s.checkLocaleCollision(locale.Code, archive, mode); err != nil {
				return err
			}
		}
	}
	return nil
}

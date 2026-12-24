package content

import (
	"database/sql"
	"encoding/json"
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
	if pending, err := readPendingDefaultLocaleMigration(s.db); err != nil {
		return err
	} else if pending != nil && pending.From == info.Language {
		return fmt.Errorf("finish the interrupted default language switch to %q before changing other public languages", pending.To)
	}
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
		name = i18n.LocaleDisplayName(code)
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

// ErrDefaultLocaleLocked is returned when changing the default public language
// would conflict with additional enabled languages or multilingual content.
var ErrDefaultLocaleLocked = errors.New("the default public language can only be changed while the site has a single language and no content in other languages")

const defaultLocaleMigrationOption = "i18n.default_locale_migration"

type pendingDefaultLocaleMigration struct {
	From string `json:"from"`
	To   string `json:"to"`
	Name string `json:"name,omitempty"`
}

var publicContentLocaleTables = []string{"posts", "categories", "tags", "menus"}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func readPendingDefaultLocaleMigration(q rowQuerier) (*pendingDefaultLocaleMigration, error) {
	var raw string
	err := q.QueryRow(`SELECT value FROM site_options WHERE key_name = ?`, defaultLocaleMigrationOption).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending default language migration: %w", err)
	}
	var m pendingDefaultLocaleMigration
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("decode pending default language migration: %w", err)
	}
	m.From = i18n.Normalize(m.From)
	m.To = i18n.Normalize(m.To)
	m.Name = strings.TrimSpace(m.Name)
	if m.From == "" || m.To == "" || m.From == m.To {
		return nil, nil
	}
	return &m, nil
}

func hasOtherLocales(q rowQuerier, allowed ...string) (bool, error) {
	var where string
	args := make([]any, len(allowed))
	for i, loc := range allowed {
		args[i] = loc
	}
	if len(allowed) == 1 {
		where = `<> ?`
	} else {
		where = `NOT IN (` + strings.TrimRight(strings.Repeat("?,", len(allowed)), ",") + `)`
	}
	var found int
	err := q.QueryRow(`SELECT 1 FROM locales WHERE is_active = 1 AND code `+where+` LIMIT 1`, args...).Scan(&found)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("check active public languages: %w", err)
	}
	for _, table := range publicContentLocaleTables {
		err = q.QueryRow(`SELECT 1 FROM `+table+` WHERE locale `+where+` LIMIT 1`, args...).Scan(&found)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("check %s languages: %w", table, err)
		}
	}
	return false, nil
}

func canChangeDefaultPublicLocale(q rowQuerier, current string) (bool, error) {
	pending, err := readPendingDefaultLocaleMigration(q)
	if err != nil {
		return false, err
	}
	if pending != nil && pending.From == current {
		other, err := hasOtherLocales(q, pending.From, pending.To)
		return !other, err
	}
	other, err := hasOtherLocales(q, current)
	return !other, err
}

// CanChangeDefaultPublicLocale reports whether the site is strictly in
// single-language mode (no other active language and no content rows in other
// languages), or resuming an interrupted switch on a stateless DB adapter,
// making it safe to switch the default public language without altering public URLs.
func (s *SiteService) CanChangeDefaultPublicLocale() (bool, error) {
	return canChangeDefaultPublicLocale(s.db, s.Info().Language)
}

// ValidateOptions validates general site routing options before writing.
func (s *SiteService) ValidateOptions(opts []Option) error {
	return s.validatePublicRouting(opts)
}

// ChangeDefaultPublicLocale updates the default public language and migrates
// all existing single-language content rows (posts, categories, tags, menus,
// and auto-locale media tags) to the new language. It returns
// ErrDefaultLocaleLocked if any other language is active or has content.
// On stateless adapters without interactive transactions, a migration marker
// is written before content updates so an interrupted switch can be resumed.
func (s *SiteService) ChangeDefaultPublicLocale(code, name string) (err error) {
	code = i18n.Normalize(code)
	name = strings.TrimSpace(name)
	if !ValidPublicLocale(code) || len([]rune(name)) > 100 {
		return errors.New("invalid public language code or name")
	}

	current := s.Info().Language
	now := core.NowUTC()

	if code == current {
		if name == "" {
			return nil
		}
		if _, err := s.db.Exec(`
			INSERT INTO locales (code, name, is_active, is_default, sort_order, created_at)
			VALUES (?, ?, 1, 1, 0, ?)
			ON CONFLICT(code) DO UPDATE SET name = excluded.name
		`, code, name, now); err != nil {
			return fmt.Errorf("update default public language name: %w", err)
		}
		s.db.BumpSiteOptionsGen()
		s.InvalidateCache()
		return nil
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

	pending, err := readPendingDefaultLocaleMigration(tx)
	if err != nil {
		return err
	}
	if pending != nil && pending.From == current {
		if code != pending.To {
			return fmt.Errorf("a previous default language switch to %q was interrupted; retry switching to %q first", pending.To, pending.To)
		}
		other, checkErr := hasOtherLocales(tx, pending.From, pending.To)
		if checkErr != nil {
			return checkErr
		}
		if other {
			return ErrDefaultLocaleLocked
		}
		if name == "" && pending.Name != "" {
			name = pending.Name
		}
	} else {
		other, checkErr := hasOtherLocales(tx, current)
		if checkErr != nil {
			return checkErr
		}
		if other {
			return ErrDefaultLocaleLocked
		}
	}

	if name == "" {
		var existingName string
		lookupErr := tx.QueryRow(`SELECT name FROM locales WHERE code = ?`, code).Scan(&existingName)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("read existing locale name: %w", lookupErr)
		}
		existingName = strings.TrimSpace(existingName)
		if existingName != "" && existingName != code {
			name = existingName
		} else {
			name = i18n.LocaleDisplayName(code)
		}
	}

	markerRaw, err := json.Marshal(pendingDefaultLocaleMigration{From: current, To: code, Name: name})
	if err != nil {
		return fmt.Errorf("encode pending default language migration: %w", err)
	}
	if _, err = tx.Exec(upsertSiteOptionSQL, defaultLocaleMigrationOption, string(markerRaw), "general", now); err != nil {
		return fmt.Errorf("record pending default language migration: %w", err)
	}

	for _, table := range publicContentLocaleTables {
		if _, err = tx.Exec(`UPDATE `+table+` SET locale = ? WHERE locale = ?`, code, current); err != nil {
			return fmt.Errorf("update %s language: %w", table, err)
		}
	}

	oldMediaTag := "lang:" + current
	newMediaTag := "lang:" + code
	if _, err = tx.Exec(`
		DELETE FROM media_tags
		WHERE source = 'auto_locale' AND tag = ?
		  AND media_id IN (SELECT media_id FROM (SELECT media_id FROM media_tags WHERE tag = ?) AS existing_mt)
	`, oldMediaTag, newMediaTag); err != nil {
		return fmt.Errorf("deduplicate auto media language tags: %w", err)
	}
	if _, err = tx.Exec(`UPDATE media_tags SET tag = ? WHERE source = 'auto_locale' AND tag = ?`, newMediaTag, oldMediaTag); err != nil {
		return fmt.Errorf("update auto media language tags: %w", err)
	}

	if _, err = tx.Exec(`
		INSERT INTO locales (code, name, is_active, is_default, sort_order, created_at)
		VALUES (?, ?, 1, 1, 0, ?)
		ON CONFLICT(code) DO UPDATE SET name = excluded.name, is_active = excluded.is_active, is_default = excluded.is_default, sort_order = excluded.sort_order
	`, code, name, now); err != nil {
		return fmt.Errorf("activate new default public language: %w", err)
	}
	if _, err = tx.Exec(`DELETE FROM locales WHERE code = ?`, current); err != nil {
		return fmt.Errorf("remove previous default public language: %w", err)
	}

	rawLang, err := json.Marshal(code)
	if err != nil {
		return fmt.Errorf("encode site.language: %w", err)
	}
	if _, err = tx.Exec(upsertSiteOptionSQL, "site.language", string(rawLang), "general", now); err != nil {
		return fmt.Errorf("save site.language: %w", err)
	}
	if _, err = tx.Exec(`DELETE FROM site_options WHERE key_name = ?`, defaultLocaleMigrationOption); err != nil {
		return fmt.Errorf("clear pending default language migration: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return err
	}
	s.db.BumpSiteOptionsGen()
	s.InvalidateCache()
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
			var err error
			if pending, pErr := readPendingDefaultLocaleMigration(s.db); pErr != nil {
				return pErr
			} else if pending != nil && pending.From == info.Language {
				err = s.db.QueryRow(`SELECT 1 FROM posts WHERE id = ? AND post_type = 'page' AND status = 'published' AND locale IN (?, ?)`, id, pending.From, pending.To).Scan(&valid)
			} else {
				err = s.db.QueryRow(`SELECT 1 FROM posts WHERE id = ? AND post_type = 'page' AND status = 'published' AND locale = ?`, id, info.Language).Scan(&valid)
			}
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

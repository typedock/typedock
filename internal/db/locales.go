package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
)

// SiteLocale returns the configured default content language, reserving the
// English fallback for a missing or empty option.
func (d *DB) SiteLocale(ctx context.Context) (string, error) {
	locale, _, err := d.readSiteLocale(ctx)
	return locale, err
}

func (d *DB) readSiteLocale(ctx context.Context) (locale, stored string, err error) {
	var raw string
	err = d.QueryRowContext(ctx, `SELECT value FROM site_options WHERE key_name = 'site.language'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "en", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read site.language: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return "", "", fmt.Errorf("decode site.language: %w", err)
	}
	if strings.TrimSpace(stored) == "" {
		return "en", stored, nil
	}
	locale = i18n.Normalize(stored)
	if locale == "" || len(locale) > 10 {
		return "", stored, fmt.Errorf("invalid public language %q", stored)
	}
	return locale, stored, nil
}

func (d *DB) seedPublicLocales(locale string) error {
	name := locale
	switch locale {
	case "en":
		name = "English"
	case "ja":
		name = "日本語"
	}
	_, err := d.Exec(`
		INSERT INTO locales (code, name, is_default, is_active, sort_order, created_at)
		VALUES (?, ?, 1, 1, 0, ?) ON CONFLICT(code) DO NOTHING
	`, locale, name, core.NowUTC())
	if err != nil {
		return fmt.Errorf("ensure default public language %q: %w", locale, err)
	}
	if _, err := d.Exec(`
		UPDATE locales SET is_active = CASE WHEN code = ? THEN 1 ELSE 0 END,
			is_default = CASE WHEN code = ? THEN 1 ELSE 0 END
		WHERE (code = ? AND (is_active <> 1 OR is_default <> 1))
		   OR (code <> ? AND (is_active <> 0 OR is_default <> 0))
	`, locale, locale, locale, locale); err != nil {
		return fmt.Errorf("set up single public language %q: %w", locale, err)
	}
	return nil
}

// CheckPublicLocalePath protects the root segment of an enabled language.
func (d *DB) CheckPublicLocalePath(path string) error {
	first, _, _ := strings.Cut(strings.Trim(strings.TrimSpace(path), "/"), "/")
	if first == "" {
		return nil
	}
	code := strings.ToLower(first)
	if i18n.Normalize(code) != code || len(code) > 10 {
		return nil
	}
	def, err := d.SiteLocale(context.Background())
	if err != nil {
		return err
	}
	if code == def {
		return nil
	}
	var enabled int
	err = d.QueryRow(`SELECT 1 FROM locales WHERE code = ? AND is_active = 1`, code).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("path segment %q is reserved by an enabled public language", first)
}

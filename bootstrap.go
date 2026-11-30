package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/typedock/typedock/internal/db"
)

// resolveHTTPAddr determines the standalone HTTP listen address.
// Precedence: explicit -http flag > TYPEDOCK_HTTP_ADDR > PORT > defaultFlagVal.
func resolveHTTPAddr(defaultFlagVal string, flagExplicit bool) string {
	if flagExplicit {
		return defaultFlagVal
	}
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_HTTP_ADDR")); v != "" {
		return v
	}
	if p := strings.TrimSpace(os.Getenv("PORT")); p != "" {
		if strings.Contains(p, ":") {
			return p
		}
		return ":" + p
	}
	return defaultFlagVal
}

// bootstrapFromEnv performs zero-touch initial setup for container / headless deployments
// when TYPEDOCK_ADMIN_EMAIL and TYPEDOCK_ADMIN_PASSWORD are provided and no users exist yet.
// It is idempotent: once at least one user exists, it becomes a no-op.
func bootstrapFromEnv(database *db.DB, logger *slog.Logger) (bool, error) {
	email := strings.TrimSpace(os.Getenv("TYPEDOCK_ADMIN_EMAIL"))
	password := os.Getenv("TYPEDOCK_ADMIN_PASSWORD")

	if email == "" && password == "" {
		return false, nil
	}

	hasUsers, err := database.HasUsers()
	if err != nil {
		return false, fmt.Errorf("check existing users: %w", err)
	}
	if hasUsers {
		return false, nil
	}

	if email == "" || password == "" {
		return false, fmt.Errorf("headless bootstrap requires both TYPEDOCK_ADMIN_EMAIL and TYPEDOCK_ADMIN_PASSWORD")
	}
	if !strings.Contains(email, "@") {
		return false, fmt.Errorf("TYPEDOCK_ADMIN_EMAIL must be a valid email address")
	}
	if len(password) < 8 {
		return false, fmt.Errorf("TYPEDOCK_ADMIN_PASSWORD must be at least 8 characters")
	}

	opts := db.SeedOptions{
		SiteName:          strings.TrimSpace(os.Getenv("TYPEDOCK_SITE_NAME")),
		SiteDescription:   strings.TrimSpace(os.Getenv("TYPEDOCK_SITE_DESCRIPTION")),
		SiteLanguage:      strings.TrimSpace(os.Getenv("TYPEDOCK_SITE_LANGUAGE")),
		AdminEmail:        email,
		AdminName:         strings.TrimSpace(os.Getenv("TYPEDOCK_ADMIN_NAME")),
		AdminPassword:     password,
		ActiveTheme:       strings.TrimSpace(os.Getenv("TYPEDOCK_THEME")),
		PostsArchiveSlug:  strings.TrimSpace(os.Getenv("TYPEDOCK_POSTS_SLUG")),
		PostsArchiveLabel: strings.TrimSpace(os.Getenv("TYPEDOCK_POSTS_LABEL")),
		WithDemo:          parseEnvBool(os.Getenv("TYPEDOCK_SEED_DEMO")),
	}

	if _, err := database.SeedInitial(opts); err != nil {
		return false, fmt.Errorf("headless bootstrap seed: %w", err)
	}

	if adminLocale := strings.TrimSpace(os.Getenv("TYPEDOCK_ADMIN_LOCALE")); adminLocale != "" {
		_ = database.UpsertSiteOption("site.admin_locale", adminLocale, "general")
	} else {
		_ = database.UpsertSiteOption("site.admin_locale", "auto", "general")
	}

	if logger != nil {
		lang := opts.SiteLanguage
		if lang == "" {
			lang = "en"
		}
		theme := opts.ActiveTheme
		if theme == "" {
			theme = "default"
		}
		siteName := opts.SiteName
		if siteName == "" {
			siteName = "TypeDock"
		}
		logger.Info("bootstrapped TypeDock from environment",
			"admin_email", email,
			"site_name", siteName,
			"theme", theme,
			"language", lang,
			"demo", opts.WithDemo,
		)
	}
	return true, nil
}

func parseEnvBool(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

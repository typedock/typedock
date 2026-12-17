package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/cli"
	"github.com/typedock/typedock/internal/core"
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

type bootstrapAPIKeyFilePayload struct {
	ID               string   `json:"id"`
	Key              string   `json:"key"`
	KeyPrefix        string   `json:"key_prefix"`
	Name             string   `json:"name"`
	ServiceAccountID string   `json:"service_account_id"`
	Scopes           []string `json:"scopes"`
	Purpose          string   `json:"purpose"`
	CreatedBy        string   `json:"created_by"`
	ExpiresAt        string   `json:"expires_at"`
	CreatedAt        string   `json:"created_at"`
}

// bootstrapFromEnv performs zero-touch initial setup for container / headless deployments
// when TYPEDOCK_ADMIN_EMAIL + TYPEDOCK_ADMIN_PASSWORD and/or TYPEDOCK_BOOTSTRAP_API_KEY_FILE
// are provided and no users exist yet.
// It is idempotent: once at least one user (human or service account) exists, it becomes a no-op.
func bootstrapFromEnv(database *db.DB, logger *slog.Logger) (bool, error) {
	email := strings.TrimSpace(os.Getenv("TYPEDOCK_ADMIN_EMAIL"))
	password := os.Getenv("TYPEDOCK_ADMIN_PASSWORD")
	keyFile := strings.TrimSpace(os.Getenv("TYPEDOCK_BOOTSTRAP_API_KEY_FILE"))
	scopesRaw := strings.TrimSpace(os.Getenv("TYPEDOCK_BOOTSTRAP_SCOPES"))

	if email == "" && password == "" && keyFile == "" && scopesRaw == "" {
		return false, nil
	}

	hasUsers, err := database.HasUsers()
	if err != nil {
		return false, fmt.Errorf("check existing users: %w", err)
	}
	if hasUsers {
		return false, nil
	}

	if (email != "" || password != "") && (email == "" || password == "") {
		return false, fmt.Errorf("headless bootstrap requires both TYPEDOCK_ADMIN_EMAIL and TYPEDOCK_ADMIN_PASSWORD")
	}
	if email != "" {
		if !strings.Contains(email, "@") {
			return false, fmt.Errorf("TYPEDOCK_ADMIN_EMAIL must be a valid email address")
		}
		if len(password) < 8 {
			return false, fmt.Errorf("TYPEDOCK_ADMIN_PASSWORD must be at least 8 characters")
		}
	}

	var (
		bootstrapScopes  []string
		bootstrapExpires string
		bootstrapName    string
		bootstrapPurpose string
	)
	if keyFile != "" || scopesRaw != "" {
		if keyFile == "" {
			return false, fmt.Errorf("TYPEDOCK_BOOTSTRAP_API_KEY_FILE is required when TYPEDOCK_BOOTSTRAP_SCOPES is set")
		}
		bootstrapScopes = cli.ParseScopeList(scopesRaw)
		if len(bootstrapScopes) == 0 {
			return false, fmt.Errorf("TYPEDOCK_BOOTSTRAP_SCOPES is required when TYPEDOCK_BOOTSTRAP_API_KEY_FILE is set")
		}
		for _, sc := range bootstrapScopes {
			if !auth.IsValidScope(sc) {
				return false, fmt.Errorf("invalid scope %q in TYPEDOCK_BOOTSTRAP_SCOPES", sc)
			}
		}
		rawExp := strings.TrimSpace(os.Getenv("TYPEDOCK_BOOTSTRAP_API_KEY_EXPIRES"))
		if rawExp == "" {
			rawExp = "90d"
		}
		expTime, err := auth.ParseExpiry(rawExp)
		if err != nil {
			return false, fmt.Errorf("invalid TYPEDOCK_BOOTSTRAP_API_KEY_EXPIRES: %w", err)
		}
		bootstrapExpires = core.FormatTime(expTime)
		bootstrapName = strings.TrimSpace(os.Getenv("TYPEDOCK_BOOTSTRAP_API_KEY_NAME"))
		if bootstrapName == "" {
			bootstrapName = "bootstrap-agent"
		}
		bootstrapPurpose = strings.TrimSpace(os.Getenv("TYPEDOCK_BOOTSTRAP_API_KEY_PURPOSE"))
		if bootstrapPurpose == "" {
			bootstrapPurpose = "headless bootstrap"
		}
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

	adminLocale := strings.TrimSpace(os.Getenv("TYPEDOCK_ADMIN_LOCALE"))
	if adminLocale == "" {
		adminLocale = "auto"
	}
	if err := database.UpsertSiteOption("site.admin_locale", adminLocale, "general"); err != nil {
		return false, fmt.Errorf("save admin_locale: %w", err)
	}

	if keyFile != "" {
		authSvc := auth.NewService(database, "")
		sa, err := authSvc.CreateServiceAccount(bootstrapName)
		if err != nil {
			return false, fmt.Errorf("create bootstrap service account: %w", err)
		}
		plainKey, keyRec, err := authSvc.CreateAPIKeyWithOptions(auth.APIKeyCreateOptions{
			UserID:          sa.ID,
			Name:            bootstrapName,
			Permissions:     bootstrapScopes,
			Purpose:         bootstrapPurpose,
			CreatedBy:       "bootstrap:env",
			ExpiresAt:       bootstrapExpires,
			RequireScopes:   true,
			RequireMetadata: true,
			ValidateScopes:  true,
		})
		if err != nil {
			return false, fmt.Errorf("create bootstrap api key: %w", err)
		}
		payload := bootstrapAPIKeyFilePayload{
			ID:               keyRec.ID,
			Key:              plainKey,
			KeyPrefix:        keyRec.KeyPrefix,
			Name:             keyRec.Name,
			ServiceAccountID: sa.ID,
			Scopes:           keyRec.Permissions,
			Purpose:          keyRec.Purpose,
			CreatedBy:        keyRec.CreatedBy,
			ExpiresAt:        keyRec.ExpiresAt,
			CreatedAt:        keyRec.CreatedAt,
		}
		if err := writeSecretJSONFile(keyFile, payload); err != nil {
			return false, fmt.Errorf("write TYPEDOCK_BOOTSTRAP_API_KEY_FILE: %w", err)
		}
		if logger != nil {
			logger.Info("issued headless bootstrap api key",
				"key_id", keyRec.ID,
				"key_prefix", keyRec.KeyPrefix,
				"key_file", keyFile,
				"scopes", strings.Join(keyRec.Permissions, ","),
				"expires_at", keyRec.ExpiresAt,
			)
		}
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

func writeSecretJSONFile(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmpFile, err := os.CreateTemp(dir, ".typedock-key-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Debug("remove temp key file failed", "path", tmpPath, "err", rmErr)
			}
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		if closeErr := tmpFile.Close(); closeErr != nil {
			slog.Debug("close temp key file failed", "err", closeErr)
		}
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		if closeErr := tmpFile.Close(); closeErr != nil {
			slog.Debug("close temp key file failed", "err", closeErr)
		}
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(path, 0o600)
}

func parseEnvBool(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

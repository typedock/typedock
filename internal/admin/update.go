package admin

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/update"
)

func (h *Handler) registerUpdateRoutes(
	mux *http.ServeMux,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/settings/update", requirePerm("settings:manage", h.handleSettingsUpdateGet))
	mux.Handle("POST /admin/settings/update/config", requirePerm("settings:manage", h.handleSettingsUpdateConfig))
	mux.Handle("POST /admin/settings/update/check", requirePerm("settings:manage", h.handleSettingsUpdateCheck))
	mux.Handle("POST /admin/settings/update/apply", requirePerm("settings:manage", h.handleSettingsUpdateApply))
	mux.Handle("POST /admin/settings/update/rollback", requirePerm("settings:manage", h.handleSettingsUpdateRollback))
}

// resolveUpdateSettings resolves the update manifest URL and trusted hybrid signinghybrid signing keyring
// strictly from server-side configuration / environment variables / compiled-in keys.
// Database (site_options) overrides are intentionally ignored so an admin UI or DB compromise
// cannot redirect self-updates to an attacker-controlled server or replace the signing key.
func (h *Handler) resolveUpdateSettings() (manifestURL string, trustedKeys []string, keyringErr error) {
	if h.Config != nil {
		manifestURL = strings.TrimSpace(h.Config.UpdateManifestURL)
	}
	trustedKeys, keyringErr = update.ResolveTrustedPublicKeys(h.Config)
	if keyringErr != nil {
		slog.Error("failed to resolve trusted update keyring", "err", keyringErr)
	}
	return manifestURL, trustedKeys, keyringErr
}

func detectRuntimeMode() (mode string, isDocker bool) {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "Docker", true
	}
	if core.IsFastCGI() {
		return "FastCGI", false
	}
	if core.IsCGI() {
		return "CGI", false
	}
	return "Standalone HTTP", false
}

func (h *Handler) updateTemplateData(manifestURL string, trustedKeys []string, keyringErr error, checkResult *update.CheckResult) map[string]any {
	exe, _ := os.Executable()
	hasPrev := false
	if exe != "" {
		if _, err := os.Stat(exe + ".prev"); err == nil {
			hasPrev = true
		}
	}
	runtimeMode, isDocker := detectRuntimeMode()
	effectiveSource := manifestURL
	if effectiveSource == "" {
		effectiveSource = update.DefaultManifestURL
	}
	keyIDs := update.KeyringIDs(trustedKeys)
	keyringErrMsg := ""
	if keyringErr != nil {
		keyringErrMsg = core.PublicError(h.Config, "invalid or corrupt release keyring (updates blocked)", keyringErr)
	}
	data := map[string]any{
		"current_version":  core.Version,
		"platform":         runtime.GOOS + "/" + runtime.GOARCH,
		"runtime_mode":     runtimeMode,
		"is_docker":        isDocker,
		"db_driver":        h.DB.Driver,
		"manifest_url":     manifestURL,
		"effective_source": effectiveSource,
		"default_source":   update.DefaultManifestURL,
		"has_public_keys":  len(trustedKeys) > 0,
		"keyring_count":    len(trustedKeys),
		"keyring_ids":      strings.Join(keyIDs, ", "),
		"keyring_error":    keyringErrMsg,
		"has_prev_binary":  hasPrev,
	}
	if checkResult != nil {
		data["check_result"] = checkResult
	}
	return data
}

func (h *Handler) handleSettingsUpdateGet(w http.ResponseWriter, r *http.Request) {
	manifestURL, trustedKeys, keyringErr := h.resolveUpdateSettings()
	h.render(w, r, "settings_update.html", "update", h.updateTemplateData(manifestURL, trustedKeys, keyringErr, nil))
}

func (h *Handler) handleSettingsUpdateConfig(w http.ResponseWriter, r *http.Request) {
	// For security, update source URL and hybrid signinghybrid signing public keys cannot be modified via the web UI or database.
	setFlash(w, r, "error", "For security, update source URL and release signingrelease signing public keys must be configured via server environment variables (UPDATE_MANIFEST_URL, UPDATE_PUBLIC_KEYS) or config.json outside webroot.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
}

func (h *Handler) handleSettingsUpdateCheck(w http.ResponseWriter, r *http.Request) {
	manifestURL, trustedKeys, keyringErr := h.resolveUpdateSettings()
	upd := update.NewUpdater(h.Config)
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	check, err := upd.CheckLatest(ctx, manifestURL)
	if err != nil {
		setFlash(w, r, "error", "Update check failed: "+core.PublicError(h.Config, "unable to reach update source", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	h.render(w, r, "settings_update.html", "update", h.updateTemplateData(manifestURL, trustedKeys, keyringErr, check))
}

func (h *Handler) handleSettingsUpdateApply(w http.ResponseWriter, r *http.Request) {
	manifestURL, _, keyringErr := h.resolveUpdateSettings()
	if keyringErr != nil {
		setFlash(w, r, "error", "Self-update blocked: "+core.PublicError(h.Config, "invalid or corrupt release keyring", keyringErr))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	upd := update.NewUpdater(h.Config)
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	check, err := upd.CheckLatest(ctx, manifestURL)
	if err != nil {
		setFlash(w, r, "error", "Update check failed: "+core.PublicError(h.Config, "unable to reach update source", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	if !check.UpdateAvailable {
		setFlash(w, r, "info", fmt.Sprintf("Already up to date (%s).", check.CurrentVersion))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	res, err := upd.Apply(ctx, check, "", "")
	if err != nil {
		setFlash(w, r, "error", "Self-update failed: "+core.PublicError(h.Config, "verification or installation failed", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}

	details := fmt.Sprintf("verified: %s", res.Verification)
	if res.AssetsUpdated > 0 {
		details += fmt.Sprintf(", %d admin assets updated", res.AssetsUpdated)
	}
	if len(res.PluginsUpdated) > 0 {
		details += fmt.Sprintf(", %d bundled plugins updated (%s)", len(res.PluginsUpdated), strings.Join(res.PluginsUpdated, ", "))
	}
	restartHint := "Restart the server process to activate the new version."
	if core.IsCGI() {
		restartHint = "CGI mode activates the new binary automatically on the next request."
	} else if core.IsFastCGI() {
		restartHint = "FastCGI worker is restarting automatically; reload this page in a moment."
	}

	setFlash(w, r, "success", fmt.Sprintf("Updated to %s (%s). %s", res.Version, details, restartHint))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)

	if core.IsFastCGI() {
		scheduleFastCGIRestart()
	}
}

func (h *Handler) handleSettingsUpdateRollback(w http.ResponseWriter, r *http.Request) {
	if err := update.NewUpdater(h.Config).Rollback(""); err != nil {
		setFlash(w, r, "error", "Rollback failed: "+core.PublicError(h.Config, "unable to restore previous binary", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	restartHint := "Restart the server process to activate."
	if core.IsCGI() {
		restartHint = "CGI mode activates the restored binary automatically on the next request."
	} else if core.IsFastCGI() {
		restartHint = "FastCGI worker is restarting automatically; reload this page in a moment."
	}
	setFlash(w, r, "success", "Rolled back binary, admin assets, and bundled plugins from previous backup. "+restartHint)
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)

	if core.IsFastCGI() {
		scheduleFastCGIRestart()
	}
}

// scheduleFastCGIRestart exits the current FastCGI worker shortly after flushing
// the HTTP response so mod_fcgid spawns the newly swapped binary automatically.
func scheduleFastCGIRestart() {
	go func() {
		time.Sleep(1500 * time.Millisecond)
		os.Exit(0)
	}()
}

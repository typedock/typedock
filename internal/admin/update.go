package admin

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/content"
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

func (h *Handler) resolveUpdateSettings() (manifestURL, pubKey string) {
	manifestURL = strings.TrimSpace(h.Site.GetString("update.manifest_url", ""))
	if manifestURL == "" && h.Config != nil {
		manifestURL = strings.TrimSpace(h.Config.UpdateManifestURL)
	}
	pubKey = strings.TrimSpace(h.Site.GetString("update.public_key", ""))
	if pubKey == "" && h.Config != nil {
		pubKey = strings.TrimSpace(h.Config.UpdatePublicKey)
	}
	return manifestURL, pubKey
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

func (h *Handler) updateTemplateData(manifestURL, pubKey string, checkResult *update.CheckResult) map[string]any {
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
	data := map[string]any{
		"current_version":  core.Version,
		"platform":         runtime.GOOS + "/" + runtime.GOARCH,
		"runtime_mode":     runtimeMode,
		"is_docker":        isDocker,
		"db_driver":        h.DB.Driver,
		"manifest_url":     manifestURL,
		"effective_source": effectiveSource,
		"default_source":   update.DefaultManifestURL,
		"public_key":       pubKey,
		"has_custom_cfg":   manifestURL != "" || pubKey != "",
		"has_prev_binary":  hasPrev,
	}
	if checkResult != nil {
		data["check_result"] = checkResult
	}
	return data
}

func (h *Handler) handleSettingsUpdateGet(w http.ResponseWriter, r *http.Request) {
	manifestURL, pubKey := h.resolveUpdateSettings()
	h.render(w, r, "settings_update.html", "update", h.updateTemplateData(manifestURL, pubKey, nil))
}

func (h *Handler) handleSettingsUpdateConfig(w http.ResponseWriter, r *http.Request) {
	err := h.Site.SetMany("update", []content.Option{
		{Key: "update.manifest_url", Value: strings.TrimSpace(r.FormValue("manifest_url"))},
		{Key: "update.public_key", Value: strings.TrimSpace(r.FormValue("public_key"))},
	})
	if err != nil {
		setFlash(w, r, "error", "Failed to save update settings: "+err.Error())
	} else {
		setFlash(w, r, "success", "Update settings saved.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
}

func (h *Handler) handleSettingsUpdateCheck(w http.ResponseWriter, r *http.Request) {
	manifestURL, pubKey := h.resolveUpdateSettings()
	upd := update.NewUpdater(h.Config)
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	check, err := upd.CheckLatest(ctx, manifestURL)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Update check failed: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	h.render(w, r, "settings_update.html", "update", h.updateTemplateData(manifestURL, pubKey, check))
}

func (h *Handler) handleSettingsUpdateApply(w http.ResponseWriter, r *http.Request) {
	manifestURL, pubKey := h.resolveUpdateSettings()
	upd := update.NewUpdater(h.Config)
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	check, err := upd.CheckLatest(ctx, manifestURL)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Update check failed: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	res, err := upd.Apply(ctx, check, pubKey, "")
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Self-update failed: %v", err))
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
		setFlash(w, r, "error", fmt.Sprintf("Rollback failed: %v", err))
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

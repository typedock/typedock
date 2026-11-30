package admin

import (
	"context"
	"fmt"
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

func (h *Handler) handleSettingsUpdateGet(w http.ResponseWriter, r *http.Request) {
	manifestURL, pubKey := h.resolveUpdateSettings()
	exe, _ := os.Executable()
	hasPrev := false
	if exe != "" {
		if _, err := os.Stat(exe + ".prev"); err == nil {
			hasPrev = true
		}
	}
	h.render(w, r, "settings_update.html", "update", map[string]any{
		"current_version": core.Version,
		"platform":        runtime.GOOS + "/" + runtime.GOARCH,
		"db_driver":       h.DB.Driver,
		"manifest_url":    manifestURL,
		"public_key":      pubKey,
		"has_prev_binary": hasPrev,
	})
}

func (h *Handler) handleSettingsUpdateConfig(w http.ResponseWriter, r *http.Request) {
	_ = h.Site.Set("update.manifest_url", strings.TrimSpace(r.FormValue("manifest_url")), "update")
	_ = h.Site.Set("update.public_key", strings.TrimSpace(r.FormValue("public_key")), "update")
	setFlash(w, r, "success", "Update settings saved.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
}

func (h *Handler) handleSettingsUpdateCheck(w http.ResponseWriter, r *http.Request) {
	manifestURL, pubKey := h.resolveUpdateSettings()
	upd := update.NewUpdater(h.Config)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	check, err := upd.CheckLatest(ctx, manifestURL)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Update check failed: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	exe, _ := os.Executable()
	hasPrev := false
	if exe != "" {
		_, errPrev := os.Stat(exe + ".prev")
		hasPrev = errPrev == nil
	}
	h.render(w, r, "settings_update.html", "update", map[string]any{
		"current_version": core.Version,
		"platform":        runtime.GOOS + "/" + runtime.GOARCH,
		"db_driver":       h.DB.Driver,
		"manifest_url":    manifestURL,
		"public_key":      pubKey,
		"has_prev_binary": hasPrev,
		"check_result":    check,
	})
}

func (h *Handler) handleSettingsUpdateApply(w http.ResponseWriter, r *http.Request) {
	manifestURL, pubKey := h.resolveUpdateSettings()
	upd := update.NewUpdater(h.Config)
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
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
	setFlash(w, r, "success", fmt.Sprintf("Updated binary to %s (verified minisign: %s). Restart the process (e.g. pkill -x app.fcgi) to activate.", res.Version, res.TrustedComment))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
}

func (h *Handler) handleSettingsUpdateRollback(w http.ResponseWriter, r *http.Request) {
	if err := update.Rollback(""); err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Rollback failed: %v", err))
	} else {
		setFlash(w, r, "success", "Rolled back binary from .prev backup. Restart the process to activate.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
}

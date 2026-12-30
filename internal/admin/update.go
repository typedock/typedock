package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/update"
)

const (
	updateCheckCacheNamespace    = "update-check"
	updateCheckHTTPNamespace     = "update-check-http"
	updateCheckCacheTTL          = 12 * time.Hour
	updateCheckStaleGrace        = 7 * 24 * time.Hour
	updateCheckErrorCooldown     = 1 * time.Hour
	updateCheckManifestMaxBytes  = 2 << 20
	updateCheckPendingCookieName = "td_update_check"
)

var (
	updateFetcherInitMu    sync.Mutex
	errUpdateCheckCooldown = errors.New("update check temporarily cooled down after upstream error")
)

type cachedUpdateCheck struct {
	Result    update.CheckResult `json:"result"`
	CheckedAt string             `json:"checked_at"`
}

func (h *Handler) registerUpdateRoutes(
	mux *http.ServeMux,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/settings/update", requirePerm("settings:manage", h.handleSettingsUpdateGet))
	mux.Handle("POST /admin/settings/update/config", requirePerm("settings:manage", h.handleSettingsUpdateConfig))
	mux.Handle("POST /admin/settings/update/check", requirePerm("settings:manage", h.handleSettingsUpdateCheck))
	mux.Handle("POST /admin/settings/update/apply", requirePerm("settings:manage", h.handleSettingsUpdateApply))
	mux.Handle("POST /admin/settings/update/rollback", requirePerm("settings:manage", h.handleSettingsUpdateRollback))
	mux.Handle("GET /admin/api/update/status", requirePerm("settings:manage", h.handleAPIUpdateStatus))
}

func setUpdateCheckPendingCookie(w http.ResponseWriter, r *http.Request) {
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     updateCheckPendingCookieName,
		Value:    "1",
		Path:     cookiePath,
		MaxAge:   60,
		HttpOnly: true,
		Secure:   core.IsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func popUpdateCheckPendingCookie(w http.ResponseWriter, r *http.Request) bool {
	c, err := r.Cookie(updateCheckPendingCookieName)
	if err != nil || c.Value != "1" {
		return false
	}
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     updateCheckPendingCookieName,
		Value:    "",
		Path:     cookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   core.IsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	return true
}

func (h *Handler) updateNow() time.Time {
	if h.updateNowFunc != nil {
		return h.updateNowFunc().UTC()
	}
	return time.Now().UTC()
}

func (h *Handler) effectiveUpdateRecommendDelay() time.Duration {
	if h.updateRecommendDelay > 0 {
		return h.updateRecommendDelay
	}
	return update.DefaultRecommendDelay
}

func (h *Handler) updateHTTPFetcher() *cache.HTTPFetcher {
	if h.HTTPFetcher != nil {
		return h.HTTPFetcher
	}
	updateFetcherInitMu.Lock()
	defer updateFetcherInitMu.Unlock()
	if h.fallbackUpdateFetcher != nil {
		return h.fallbackUpdateFetcher
	}
	cacheDir := ""
	if h.Config != nil && h.Config.DataDir != "" {
		cacheDir = filepath.Join(h.Config.DataDir, "cache")
	}
	h.fallbackUpdateFetcher = cache.NewHTTPFetcher(cache.NewStore(cacheDir), core.NewSafeHTTPClient(10*time.Second), slog.Default())
	return h.fallbackUpdateFetcher
}

func (h *Handler) peekCachedUpdateCheck(resolvedURL string) (*cachedUpdateCheck, cache.LookupState) {
	fetcher := h.updateHTTPFetcher()
	if fetcher == nil || fetcher.Store == nil {
		return nil, cache.LookupMiss
	}
	ent, state := fetcher.Store.Get(updateCheckCacheNamespace, "latest:"+resolvedURL)
	if ent == nil || state == cache.LookupMiss {
		return nil, cache.LookupMiss
	}
	var cached cachedUpdateCheck
	if err := json.Unmarshal(ent.Body, &cached); err != nil {
		return nil, cache.LookupMiss
	}
	cached.Result.RefreshRecommendation(h.updateNow(), h.effectiveUpdateRecommendDelay())
	return &cached, state
}

func (h *Handler) saveCachedUpdateCheck(resolvedURL string, check *update.CheckResult, checkedAt time.Time) {
	fetcher := h.updateHTTPFetcher()
	if fetcher == nil || fetcher.Store == nil || check == nil {
		return
	}
	payload := cachedUpdateCheck{
		Result:    *check,
		CheckedAt: checkedAt.UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		slog.Debug("marshal cached update check failed", "err", err)
		return
	}
	now := checkedAt.UTC()
	ent := &cache.Entry{
		Body:        raw,
		ContentType: "application/json",
		FetchedAt:   now,
		ExpiresAt:   now.Add(updateCheckCacheTTL),
		StaleUntil:  now.Add(updateCheckCacheTTL + updateCheckStaleGrace),
	}
	if err := fetcher.Store.Set(updateCheckCacheNamespace, "latest:"+resolvedURL, ent); err != nil {
		slog.Debug("save cached update check failed", "err", err)
	}
	if err := fetcher.Store.Delete(updateCheckCacheNamespace, "error-cooldown:"+resolvedURL); err != nil {
		slog.Debug("clear update check error cooldown failed", "err", err)
	}
}

func (h *Handler) inUpdateErrorCooldown(resolvedURL string) bool {
	fetcher := h.updateHTTPFetcher()
	if fetcher == nil || fetcher.Store == nil {
		return false
	}
	_, state := fetcher.Store.Get(updateCheckCacheNamespace, "error-cooldown:"+resolvedURL)
	return state == cache.LookupFresh
}

func (h *Handler) setUpdateErrorCooldown(resolvedURL string, now time.Time) {
	fetcher := h.updateHTTPFetcher()
	if fetcher == nil || fetcher.Store == nil {
		return
	}
	utcNow := now.UTC()
	ent := &cache.Entry{
		Body:        []byte("1"),
		ContentType: "text/plain",
		FetchedAt:   utcNow,
		ExpiresAt:   utcNow.Add(updateCheckErrorCooldown),
		StaleUntil:  utcNow.Add(updateCheckErrorCooldown),
	}
	if err := fetcher.Store.Set(updateCheckCacheNamespace, "error-cooldown:"+resolvedURL, ent); err != nil {
		slog.Debug("save update check error cooldown failed", "err", err)
	}
}

func (h *Handler) clearUpdateCheckCache() {
	fetcher := h.updateHTTPFetcher()
	if fetcher == nil || fetcher.Store == nil {
		return
	}
	if err := fetcher.Store.Clear(updateCheckCacheNamespace); err != nil {
		slog.Debug("clear update check cache failed", "err", err)
	}
}

func (h *Handler) checkUpdateCached(ctx context.Context, manifestURL string, forceRevalidate bool) (*update.CheckResult, string, bool, error) {
	upd := update.NewUpdater(h.Config)
	upd.Now = h.updateNow
	upd.RecommendDelay = h.effectiveUpdateRecommendDelay()
	upd.AllowInsecureHTTP = h.updateAllowInsecureHTTP
	if h.updateHTTPClient != nil {
		upd.HTTPClient = h.updateHTTPClient
	}

	resolvedURL := upd.ResolveManifestURL(manifestURL)
	validatedURL, err := update.ValidateManifestURL(resolvedURL, h.updateAllowInsecureHTTP)
	if err != nil {
		return nil, "", false, err
	}

	now := h.updateNow()
	if !forceRevalidate {
		cached, state := h.peekCachedUpdateCheck(validatedURL)
		if cached != nil && state == cache.LookupFresh {
			res := cached.Result
			return &res, cached.CheckedAt, true, nil
		}
		if h.inUpdateErrorCooldown(validatedURL) {
			if cached != nil {
				res := cached.Result
				return &res, cached.CheckedAt, true, nil
			}
			return nil, "", false, errUpdateCheckCooldown
		}
	}

	accept := "application/json"
	if parsedURL, parseErr := url.Parse(validatedURL); parseErr == nil && strings.EqualFold(parsedURL.Hostname(), "api.github.com") {
		accept = "application/vnd.github+json"
	}

	fetcher := h.updateHTTPFetcher()
	fetchOpts := cache.FetchOptions{
		Namespace:       updateCheckHTTPNamespace,
		URL:             validatedURL,
		Accept:          accept,
		UserAgent:       "TypeDock-Updater/" + core.Version,
		TTL:             updateCheckCacheTTL,
		StaleGrace:      updateCheckStaleGrace,
		MaxBytes:        updateCheckManifestMaxBytes,
		ForceRevalidate: forceRevalidate,
	}
	res, fetchErr := fetcher.Get(ctx, fetchOpts)
	if fetchErr != nil {
		if !forceRevalidate {
			h.setUpdateErrorCooldown(validatedURL, now)
		}
		return nil, "", false, fmt.Errorf("fetch update manifest: %w", fetchErr)
	}
	if res.Stale {
		h.setUpdateErrorCooldown(validatedURL, now)
		if forceRevalidate {
			return nil, "", true, errors.New("unable to reach update source")
		}
		parsed, parseErr := upd.ParseManifest(res.Body, validatedURL)
		if parseErr != nil {
			if invErr := fetcher.Invalidate(fetchOpts); invErr != nil {
				slog.Debug("invalidate invalid stale update manifest failed", "err", invErr)
			}
			return nil, "", true, parseErr
		}
		prevCheckedAt := ""
		if cached, _ := h.peekCachedUpdateCheck(validatedURL); cached != nil {
			prevCheckedAt = cached.CheckedAt
		}
		return parsed, prevCheckedAt, true, nil
	}

	parsed, parseErr := upd.ParseManifest(res.Body, validatedURL)
	if parseErr != nil {
		if invErr := fetcher.Invalidate(fetchOpts); invErr != nil {
			slog.Debug("invalidate invalid update manifest failed", "err", invErr)
		}
		if !forceRevalidate {
			h.setUpdateErrorCooldown(validatedURL, now)
		}
		return nil, "", false, parseErr
	}

	h.saveCachedUpdateCheck(validatedURL, parsed, now)
	return parsed, now.UTC().Format(time.RFC3339), res.FromCache, nil
}

func (h *Handler) configuredManifestURL() string {
	if h.Config == nil {
		return ""
	}
	return strings.TrimSpace(h.Config.UpdateManifestURL)
}

// resolveUpdateSettings resolves the update manifest URL and trusted hybrid signinghybrid signing keyring
// strictly from server-side configuration / environment variables / compiled-in keys.
// Database (site_options) overrides are intentionally ignored so an admin UI or DB compromise
// cannot redirect self-updates to an attacker-controlled server or replace the signing key.
func (h *Handler) resolveUpdateSettings() (manifestURL string, trustedKeys []string, keyringErr error) {
	manifestURL = h.configuredManifestURL()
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
		"current_version":    core.Version,
		"platform":           runtime.GOOS + "/" + runtime.GOARCH,
		"runtime_mode":       runtimeMode,
		"typedock_mode":      h.runtimeModeName(),
		"allows_self_update": h.allowsSelfUpdate(),
		"is_docker":          isDocker,
		"db_driver":          h.DB.Driver,
		"manifest_url":       manifestURL,
		"effective_source":   effectiveSource,
		"default_source":     update.DefaultManifestURL,
		"has_public_keys":    len(trustedKeys) > 0,
		"keyring_count":      len(trustedKeys),
		"keyring_ids":        strings.Join(keyIDs, ", "),
		"keyring_error":      keyringErrMsg,
		"has_prev_binary":    hasPrev && h.allowsSelfUpdate(),
	}
	if checkResult != nil {
		data["check_result"] = checkResult
	}
	return data
}

func (h *Handler) handleSettingsUpdateGet(w http.ResponseWriter, r *http.Request) {
	manifestURL, trustedKeys, keyringErr := h.resolveUpdateSettings()
	var checkResult *update.CheckResult
	var checkedAt string
	upd := update.NewUpdater(h.Config)
	resolvedURL := upd.ResolveManifestURL(manifestURL)
	if validatedURL, err := update.ValidateManifestURL(resolvedURL, h.updateAllowInsecureHTTP); err == nil {
		if cached, _ := h.peekCachedUpdateCheck(validatedURL); cached != nil {
			res := cached.Result
			checkResult = &res
			checkedAt = cached.CheckedAt
		}
	}
	data := h.updateTemplateData(manifestURL, trustedKeys, keyringErr, checkResult)
	if checkedAt != "" {
		data["last_checked_at"] = checkedAt
	}
	h.attachUpdateDelayNotice(r, data, checkResult)
	h.render(w, r, "settings_update.html", "update", data)
}

func (h *Handler) attachUpdateDelayNotice(r *http.Request, data map[string]any, check *update.CheckResult) {
	if check == nil || !check.UpdateAvailable || check.UpdateRecommended || check.RecommendedAt == "" {
		return
	}
	tz := "UTC"
	if h.Site != nil {
		if info := h.Site.Info(); info.Timezone != "" {
			tz = info.Timezone
		}
	}
	formatted := core.FormatInZone(check.RecommendedAt, tz)
	translate := h.locales.translator(h.adminLanguage(r))
	data["update_delay_notice"] = translate.Text("update.delay_notice", map[string]any{
		"recommended_at": formatted,
	})
}

func (h *Handler) handleAPIUpdateStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")

	manifestURL := h.configuredManifestURL()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	check, checkedAt, fromCache, err := h.checkUpdateCached(ctx, manifestURL, false)
	if err != nil {
		if errors.Is(err, errUpdateCheckCooldown) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"checked":   false,
				"throttled": true,
			})
			return
		}
		slog.Debug("background update check failed", "err", err)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"checked": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"checked":            true,
		"current_version":    check.CurrentVersion,
		"latest_version":     check.LatestVersion,
		"update_available":   check.UpdateAvailable,
		"update_recommended": check.UpdateRecommended,
		"published_at":       check.PublishedAt,
		"recommended_at":     check.RecommendedAt,
		"release_url":        check.ReleaseURL,
		"checked_at":         checkedAt,
		"cached":             fromCache,
	})
}

func (h *Handler) handleSettingsUpdateConfig(w http.ResponseWriter, r *http.Request) {
	if !h.allowsSelfUpdate() {
		setFlash(w, r, "error", fmt.Sprintf("In-place self-updates are disabled in %s mode. Deploy a new container image to update.", h.runtimeModeName()))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	// For security, update source URL and hybrid signinghybrid signing public keys cannot be modified via the web UI or database.
	setFlash(w, r, "error", "For security, update source URL and release signingrelease signing public keys must be configured via server environment variables (UPDATE_MANIFEST_URL, UPDATE_PUBLIC_KEYS) or config.json outside webroot.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
}

func (h *Handler) handleSettingsUpdateCheck(w http.ResponseWriter, r *http.Request) {
	manifestURL, trustedKeys, keyringErr := h.resolveUpdateSettings()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	check, checkedAt, _, err := h.checkUpdateCached(ctx, manifestURL, true)
	if err != nil {
		setFlash(w, r, "error", "Update check failed: "+core.PublicError(h.Config, "unable to reach update source", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	data := h.updateTemplateData(manifestURL, trustedKeys, keyringErr, check)
	if checkedAt != "" {
		data["last_checked_at"] = checkedAt
	}
	data["manual_check"] = true
	h.attachUpdateDelayNotice(r, data, check)
	h.render(w, r, "settings_update.html", "update", data)
}

func (h *Handler) handleSettingsUpdateApply(w http.ResponseWriter, r *http.Request) {
	if !h.allowsSelfUpdate() {
		setFlash(w, r, "error", fmt.Sprintf("In-place self-updates are disabled in %s mode. Deploy a new container image to update.", h.runtimeModeName()))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	manifestURL, _, keyringErr := h.resolveUpdateSettings()
	if keyringErr != nil {
		setFlash(w, r, "error", "Self-update blocked: "+core.PublicError(h.Config, "invalid or corrupt release keyring", keyringErr))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
	upd := update.NewUpdater(h.Config)
	upd.Now = h.updateNow
	upd.RecommendDelay = h.effectiveUpdateRecommendDelay()
	upd.AllowInsecureHTTP = h.updateAllowInsecureHTTP
	if h.updateHTTPClient != nil {
		upd.HTTPClient = h.updateHTTPClient
	}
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
	expectedVersion := strings.TrimSpace(r.PostFormValue("expected_version"))
	if expectedVersion == "" || check.LatestVersion != expectedVersion {
		resolvedURL := upd.ResolveManifestURL(manifestURL)
		if validatedURL, vErr := update.ValidateManifestURL(resolvedURL, h.updateAllowInsecureHTTP); vErr == nil {
			h.saveCachedUpdateCheck(validatedURL, check, h.updateNow())
		}
		if expectedVersion == "" {
			setFlash(w, r, "error", fmt.Sprintf("Please review release %s below and confirm before applying.", check.LatestVersion))
		} else {
			setFlash(w, r, "error", fmt.Sprintf("Latest release changed from %s to %s. Review the updated release details below and confirm again before applying.", expectedVersion, check.LatestVersion))
		}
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

	h.clearUpdateCheckCache()
	setFlash(w, r, "success", fmt.Sprintf("Updated to %s (%s). %s", res.Version, details, restartHint))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)

	if core.IsFastCGI() {
		scheduleFastCGIRestart()
	}
}

func (h *Handler) handleSettingsUpdateRollback(w http.ResponseWriter, r *http.Request) {
	if !h.allowsSelfUpdate() {
		setFlash(w, r, "error", fmt.Sprintf("In-place rollback is disabled in %s mode. Switch back to the previous container image in your deployment.", h.runtimeModeName()))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/update"), http.StatusFound)
		return
	}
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
	h.clearUpdateCheckCache()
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

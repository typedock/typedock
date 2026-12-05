package admin

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
)

const (
	maxTwoFAAttempts = 5
	twoFAWindow      = 15 * time.Minute
)

type twoFAAttemptState struct {
	count     int
	expiresAt time.Time
}

type twoFAAttemptLimiter struct {
	mu       sync.Mutex
	attempts map[string]twoFAAttemptState
}

func newTwoFAAttemptLimiter() *twoFAAttemptLimiter {
	return &twoFAAttemptLimiter{
		attempts: make(map[string]twoFAAttemptState),
	}
}

func (l *twoFAAttemptLimiter) recordFailed(key string) int {
	now := time.Now().UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempts == nil {
		l.attempts = make(map[string]twoFAAttemptState)
	}
	// Opportunistically prune expired entries so map stays bounded.
	if len(l.attempts) > 1000 {
		for k, v := range l.attempts {
			if now.After(v.expiresAt) {
				delete(l.attempts, k)
			}
		}
	}
	st := l.attempts[key]
	if now.After(st.expiresAt) {
		st = twoFAAttemptState{count: 0, expiresAt: now.Add(twoFAWindow)}
	}
	st.count++
	l.attempts[key] = st
	return st.count
}

func (l *twoFAAttemptLimiter) clear(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

func (h *Handler) twoFAAttemptKey(r *http.Request, userID string) string {
	if c, err := r.Cookie(auth.SessionCookieName); err == nil && c.Value != "" {
		return userID + ":" + c.Value
	}
	return userID
}

func (h *Handler) recordFailed2FA(key string) int {
	if h.twoFALimiter == nil {
		return 1
	}
	return h.twoFALimiter.recordFailed(key)
}

func (h *Handler) clearFailed2FA(key string) {
	if h.twoFALimiter == nil {
		return
	}
	h.twoFALimiter.clear(key)
}

func (h *Handler) registerSecurityAndAPIRoutes(
	mux *http.ServeMux,
	wrap func(http.Handler) http.Handler,
	authed func(http.HandlerFunc) http.Handler,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	// 2FA login challenge (requires active session, even before 2FA is verified)
	mux.Handle("GET /admin/login/2fa", wrap(http.HandlerFunc(h.handleLogin2FAGet)))
	mux.Handle("POST /admin/login/2fa", wrap(http.HandlerFunc(h.handleLogin2FAPost)))

	// Personal Security (TOTP 2FA setup)
	mux.Handle("GET /admin/settings/security", authed(h.handleSettingsSecurityGet))
	mux.Handle("POST /admin/settings/security/2fa/enable", authed(h.handleSettings2FAEnable))
	mux.Handle("POST /admin/settings/security/2fa/disable", authed(h.handleSettings2FADisable))

	// REST API Keys
	mux.Handle("GET /admin/settings/api", requirePerm("settings:manage", h.handleSettingsAPIGet))
	mux.Handle("POST /admin/settings/api/create", requirePerm("settings:manage", h.handleSettingsAPICreate))
	mux.Handle("POST /admin/settings/api/{id}/revoke", requirePerm("settings:manage", h.handleSettingsAPIRevoke))
}

func (h *Handler) handleLogin2FAGet(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	if u == nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	if !u.TwoFactorEnabled || auth.TwoFactorVerified(r.Context()) {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}
	h.render(w, r, "login_2fa.html", "", map[string]any{
		"email":        u.Email,
		"hide_sidebar": true,
	})
}

func (h *Handler) handleLogin2FAPost(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	if u == nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	attemptKey := h.twoFAAttemptKey(r, u.ID)
	code := strings.TrimSpace(r.FormValue("code"))
	if !h.Auth.VerifyUserTOTP(u.ID, code) {
		attempts := h.recordFailed2FA(attemptKey)
		if attempts >= maxTwoFAAttempts {
			h.clearFailed2FA(attemptKey)
			h.Auth.DestroySession(w, r)
			setFlash(w, r, "error", "Too many invalid 2FA attempts. Please sign in again.")
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
			return
		}
		h.render(w, r, "login_2fa.html", "", map[string]any{
			"email":        u.Email,
			"hide_sidebar": true,
			"error":        "Invalid 6-digit authenticator code. Please try again.",
		})
		return
	}
	h.clearFailed2FA(attemptKey)
	_ = h.Auth.MarkSession2FAVerified(r)
	http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
}

func (h *Handler) buildTOTPViewData(u *auth.User) map[string]any {
	if u == nil {
		return map[string]any{}
	}
	_, enabled, _ := h.Auth.GetTOTPSecret(u.ID)
	pendingSecret := ""
	otpauthURI := ""
	qrDataURI := ""
	if !enabled {
		pendingSecret, _ = auth.GenerateTOTPSecret()
		siteName := h.Site.GetString("site.name", "TypeDock")
		otpauthURI = auth.TOTPAuthURI(siteName, u.Email, pendingSecret)
		qrDataURI, _ = auth.TOTPQRCodeDataURI(otpauthURI)
	}
	return map[string]any{
		"totp_enabled":   enabled,
		"pending_secret": pendingSecret,
		"otpauth_uri":    otpauthURI,
		"qr_data_uri":    qrDataURI,
	}
}

func safe2FARedirect(r *http.Request) string {
	switch strings.TrimSpace(r.FormValue("redirect")) {
	case "/admin/users", "/admin/users#two-factor":
		return "/admin/users#two-factor"
	default:
		return "/admin/settings/security"
	}
}

func (h *Handler) handleSettingsSecurityGet(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	h.render(w, r, "settings_security.html", "security", h.buildTOTPViewData(u))
}

func (h *Handler) handleSettings2FAEnable(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	secret := strings.TrimSpace(r.FormValue("secret"))
	code := strings.TrimSpace(r.FormValue("code"))
	if err := h.Auth.EnableTOTP(u.ID, secret, code); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		_ = h.Auth.MarkSession2FAVerified(r)
		setFlash(w, r, "success", "Two-factor authentication (TOTP) enabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), safe2FARedirect(r)), http.StatusFound)
}

func (h *Handler) handleSettings2FADisable(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	password := r.FormValue("password")
	code := strings.TrimSpace(r.FormValue("code"))
	passwordOK := password != "" && auth.VerifyPassword(password, u.PasswordHash)
	totpOK := code != "" && h.Auth.VerifyUserTOTP(u.ID, code)
	if !passwordOK && !totpOK {
		setFlash(w, r, "error", "Please enter your current password or a valid 6-digit authenticator code to disable 2FA.")
		http.Redirect(w, r, core.URL(r.Context(), safe2FARedirect(r)), http.StatusFound)
		return
	}
	if err := h.Auth.DisableTOTP(u.ID); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "Two-factor authentication disabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), safe2FARedirect(r)), http.StatusFound)
}

func (h *Handler) handleSettingsAPIGet(w http.ResponseWriter, r *http.Request) {
	keys, _ := h.Auth.ListAPIKeys("")
	h.render(w, r, "settings_api.html", "api", map[string]any{
		"api_keys": keys,
		"new_key":  "",
	})
}

func (h *Handler) handleSettingsAPICreate(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	name := strings.TrimSpace(r.FormValue("name"))
	scopeRaw := strings.TrimSpace(r.FormValue("permissions"))
	var perms []string
	if scopeRaw != "" && scopeRaw != "*" {
		for _, p := range strings.Split(scopeRaw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				perms = append(perms, p)
			}
		}
	}
	plainKey, _, err := h.Auth.CreateAPIKey(u.ID, name, perms, "")
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/api"), http.StatusFound)
		return
	}
	keys, _ := h.Auth.ListAPIKeys("")
	h.render(w, r, "settings_api.html", "api", map[string]any{
		"api_keys":      keys,
		"new_key":       plainKey,
		"flash_success": "API key created. Copy it now — it will not be shown again.",
	})
}

func (h *Handler) handleSettingsAPIRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.Auth.RevokeAPIKey(id, ""); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "API key revoked.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/api"), http.StatusFound)
}

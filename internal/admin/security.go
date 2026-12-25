package admin

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
)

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
	if auth.IsUserLocked(u) {
		h.Auth.DestroySession(w, r)
		setFlash(w, r, "error", "Too many invalid 2FA attempts. Account temporarily locked. Please try again later.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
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
	if !u.TwoFactorEnabled || auth.TwoFactorVerified(r.Context()) {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}
	if !h.allowAuthRate(r, "2fa-login") {
		w.WriteHeader(http.StatusTooManyRequests)
		h.render(w, r, "login_2fa.html", "", map[string]any{
			"email":        u.Email,
			"hide_sidebar": true,
			"error":        "Too many verification attempts. Please wait a moment and try again.",
		})
		return
	}
	if auth.IsUserLocked(u) {
		h.Auth.DestroySession(w, r)
		setFlash(w, r, "error", "Too many invalid 2FA attempts. Account temporarily locked. Please try again later.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))
	if !h.Auth.VerifyUserTOTP(u.ID, code) {
		_, locked, err := h.Auth.RecordFailed2FAAttempt(u.ID)
		if err != nil || locked {
			h.Auth.DestroySession(w, r)
			setFlash(w, r, "error", "Too many invalid 2FA attempts. Account temporarily locked. Please try again later.")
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
	_ = h.Auth.ClearLoginAttempts(u.ID)
	if err := h.Auth.CompleteSession2FA(w, r); err != nil {
		if markErr := h.Auth.MarkSession2FAVerified(r); markErr != nil {
			slog.Warn("failed to mark session 2FA verified", "user_id", u.ID, "err", markErr)
		}
	}
	if auth.Can(u, "settings:manage") {
		setUpdateCheckPendingCookie(w, r)
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
}

func (h *Handler) buildTOTPViewData(u *auth.User) map[string]any {
	if u == nil {
		return map[string]any{}
	}
	_, enabled, _ := h.Auth.GetTOTPSecret(u.ID)
	pendingSecret := ""
	pendingSecretSig := ""
	otpauthURI := ""
	qrDataURI := ""
	if !enabled {
		pendingSecret, _ = auth.GenerateTOTPSecret()
		pendingSecretSig = h.Auth.SignPendingTOTPSecret(u.ID, pendingSecret)
		siteName := h.Site.GetString("site.name", "TypeDock")
		otpauthURI = auth.TOTPAuthURI(siteName, u.Email, pendingSecret)
		qrDataURI, _ = auth.TOTPQRCodeDataURI(otpauthURI)
	}
	return map[string]any{
		"totp_enabled":       enabled,
		"pending_secret":     pendingSecret,
		"pending_secret_sig": pendingSecretSig,
		"otpauth_uri":        otpauthURI,
		"qr_data_uri":        qrDataURI,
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
	secretSig := strings.TrimSpace(r.FormValue("secret_sig"))
	code := strings.TrimSpace(r.FormValue("code"))
	if !h.Auth.VerifyPendingTOTPSecret(u.ID, secret, secretSig) {
		setFlash(w, r, "error", "2FA setup session expired or invalid. Please reload the page and scan the QR code again.")
		http.Redirect(w, r, core.URL(r.Context(), safe2FARedirect(r)), http.StatusFound)
		return
	}
	if err := h.Auth.EnableTOTP(u.ID, secret, code); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		if err := h.Auth.CompleteSession2FA(w, r); err != nil {
			if markErr := h.Auth.MarkSession2FAVerified(r); markErr != nil {
				slog.Warn("failed to mark session 2FA verified", "user_id", u.ID, "err", markErr)
			}
		}
		setFlash(w, r, "success", "Two-factor authentication (TOTP) enabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), safe2FARedirect(r)), http.StatusFound)
}

func (h *Handler) handleSettings2FADisable(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	if !h.allowAuthRate(r, "2fa-disable") {
		setFlash(w, r, "error", "Too many attempts. Please wait a moment and try again.")
		http.Redirect(w, r, core.URL(r.Context(), safe2FARedirect(r)), http.StatusFound)
		return
	}
	password := r.FormValue("password")
	code := strings.TrimSpace(r.FormValue("code"))
	passwordOK := password != "" && auth.VerifyPassword(password, u.PasswordHash)
	totpOK := code != "" && h.Auth.VerifyUserTOTP(u.ID, code)
	if !passwordOK || !totpOK {
		setFlash(w, r, "error", "Please enter both your current password and a valid 6-digit authenticator code to disable 2FA.")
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
	if scopeRaw == "" || scopeRaw == "*" {
		setFlash(w, r, "error", "At least one explicit permission scope is required (wildcard '*' is not allowed).")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/api"), http.StatusFound)
		return
	}
	var perms []string
	for _, p := range strings.Split(scopeRaw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			perms = append(perms, p)
		}
	}
	expiresAt := ""
	if rawExp := strings.TrimSpace(r.FormValue("expires_at")); rawExp != "" {
		parsedExp, err := auth.ParseExpiry(rawExp)
		if err != nil {
			setFlash(w, r, "error", err.Error())
			http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/api"), http.StatusFound)
			return
		}
		expiresAt = core.FormatTime(parsedExp)
	}
	plainKey, _, err := h.Auth.CreateAPIKeyWithOptions(auth.APIKeyCreateOptions{
		UserID:         u.ID,
		Name:           name,
		Permissions:    perms,
		ExpiresAt:      expiresAt,
		CreatedBy:      u.Email,
		RequireScopes:  true,
		ValidateScopes: true,
	})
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

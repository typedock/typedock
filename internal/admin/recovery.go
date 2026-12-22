package admin

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/mail"
)

const (
	recoveryFileName         = ".recovery"
	recoveryAttemptsFileName = ".recovery.attempts"
	recoveryFileTTL          = 30 * time.Minute
	recoveryFutureSkew       = 5 * time.Minute
	recoveryMinCodeLen       = 24
	recoveryMaxFileBytes     = 4096
	recoveryMaxAttempts      = 5
	recoveryGrantTTL         = 10 * time.Minute
)

var (
	errRecoveryFileInvalid = errors.New("recovery file is invalid")
	errRecoveryFileExpired = errors.New("recovery file has expired")

	resetEmailLimiterMu sync.Mutex
)

func (h *Handler) allowEmailResetRate(email string) bool {
	resetEmailLimiterMu.Lock()
	limiter := h.resetEmailLimiter
	if limiter == nil {
		limiter = core.NewStrictRateLimiter(3, 10*time.Minute, 10000)
		h.resetEmailLimiter = limiter
	}
	resetEmailLimiterMu.Unlock()
	return limiter.Allow(strings.ToLower(strings.TrimSpace(email)))
}

func (h *Handler) isMailConfigured() bool {
	return h.Mail != nil && h.Mail.IsConfigured()
}

func (h *Handler) registerRecoveryRoutes(
	mux *http.ServeMux,
	wrap func(http.Handler) http.Handler,
) {
	// Email-based password reset (active only when outbound mail is configured)
	mux.Handle("GET /admin/forgot-password", wrap(http.HandlerFunc(h.handleForgotPasswordGet)))
	mux.Handle("POST /admin/forgot-password", wrap(http.HandlerFunc(h.handleForgotPasswordPost)))
	mux.Handle("GET /admin/reset-password", wrap(http.HandlerFunc(h.handleResetPasswordGet)))
	mux.Handle("POST /admin/reset-password", wrap(http.HandlerFunc(h.handleResetPasswordPost)))

	// File-based emergency recovery for SSH-less shared hosting (<DataDir>/.recovery)
	mux.Handle("GET /admin/recovery", wrap(http.HandlerFunc(h.handleFileRecoveryGet)))
	mux.Handle("POST /admin/recovery", wrap(http.HandlerFunc(h.handleFileRecoveryVerify)))
	mux.Handle("POST /admin/recovery/apply", wrap(http.HandlerFunc(h.handleFileRecoveryApply)))
}

// --- Email Password Reset ---

func (h *Handler) handleForgotPasswordGet(w http.ResponseWriter, r *http.Request) {
	if auth.CurrentUser(r.Context()) != nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}
	if !h.isMailConfigured() {
		setFlash(w, r, "error", "Password reset by email is unavailable because outbound mail is not configured.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	h.render(w, r, "forgot_password.html", "", map[string]any{
		"hide_sidebar": true,
	})
}

func (h *Handler) handleForgotPasswordPost(w http.ResponseWriter, r *http.Request) {
	if !h.isMailConfigured() {
		setFlash(w, r, "error", "Password reset by email is unavailable because outbound mail is not configured.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	email := strings.TrimSpace(strings.ToLower(r.FormValue("email")))
	if !h.allowAuthRate(r, "forgot-password") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "forgot_password.html", "", map[string]any{
			"hide_sidebar": true,
			"email":        email,
			"error":        "Too many password reset requests. Please wait a moment and try again.",
		})
		return
	}
	if email == "" || !mail.IsValidEmail(email) {
		h.renderStatus(w, r, http.StatusBadRequest, "forgot_password.html", "", map[string]any{
			"hide_sidebar": true,
			"email":        email,
			"error":        "Please enter a valid email address.",
		})
		return
	}

	// Always render the same generic confirmation to prevent account enumeration.
	if h.allowEmailResetRate(email) {
		rawToken, user, err := h.Auth.CreatePasswordResetToken(email, auth.PasswordResetTokenTTL)
		if err == nil && user != nil {
			resetURL := h.buildResetPasswordURL(r, rawToken)
			siteName := ""
			if h.Site != nil {
				siteName = strings.TrimSpace(h.Site.Info().Name)
			}
			if siteName == "" {
				siteName = "TypeDock"
			}
			body := fmt.Sprintf(
				"A password reset was requested for your %s admin account (%s).\n\n"+
					"Open the link below within 30 minutes to set a new password:\n%s\n\n"+
					"If you did not request this, you can safely ignore this email. Your existing password and 2FA settings remain unchanged.\n",
				siteName, user.Email, resetURL,
			)
			if sendErr := h.Mail.SendContext(r.Context(), mail.Message{
				To:      []string{user.Email},
				Subject: "[" + siteName + "] Password Reset",
				Body:    body,
			}); sendErr != nil {
				slog.Warn("failed to send password reset email", "user_id", user.ID, "err", sendErr)
			}
		} else if err != nil && !errors.Is(err, auth.ErrUserNotFound) && !errors.Is(err, auth.ErrServiceAccountLogin) {
			slog.Warn("failed to create password reset token", "err", err)
		}
	}

	h.render(w, r, "forgot_password.html", "", map[string]any{
		"hide_sidebar": true,
		"sent":         true,
	})
}

func (h *Handler) buildResetPasswordURL(r *http.Request, rawToken string) string {
	resetPath := core.URL(r.Context(), "/admin/reset-password")
	origin := ""
	if h.Config != nil && strings.TrimSpace(h.Config.AppURL) != "" {
		if parsed, err := url.Parse(strings.TrimSpace(h.Config.AppURL)); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			origin = parsed.Scheme + "://" + parsed.Host
			if core.BasePath(r.Context()) == "" && parsed.Path != "" && parsed.Path != "/" {
				resetPath = strings.TrimRight(parsed.Path, "/") + resetPath
			}
		}
	}
	if origin == "" {
		origin = core.RequestOrigin(r)
	}
	return origin + resetPath + "?token=" + url.QueryEscape(rawToken)
}

func (h *Handler) handleResetPasswordGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	u, err := h.Auth.VerifyPasswordResetToken(token)
	if err != nil || u == nil {
		h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
			"hide_sidebar":    true,
			"invalid":         true,
			"mail_configured": h.isMailConfigured(),
		})
		return
	}
	h.render(w, r, "reset_password.html", "", map[string]any{
		"hide_sidebar":    true,
		"token":           token,
		"email":           u.Email,
		"mail_configured": h.isMailConfigured(),
	})
}

func (h *Handler) handleResetPasswordPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := strings.TrimSpace(r.FormValue("token"))
	if !h.allowAuthRate(r, "reset-password") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "reset_password.html", "", map[string]any{
			"hide_sidebar":    true,
			"token":           token,
			"error":           "Too many attempts. Please wait a moment and try again.",
			"mail_configured": h.isMailConfigured(),
		})
		return
	}

	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	if len(password) < 8 || password != confirm {
		u, err := h.Auth.VerifyPasswordResetToken(token)
		if err != nil || u == nil {
			h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
				"hide_sidebar":    true,
				"invalid":         true,
				"mail_configured": h.isMailConfigured(),
			})
			return
		}
		errMsg := "Password must be at least 8 characters."
		if len(password) >= 8 && password != confirm {
			errMsg = "Passwords do not match."
		}
		h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
			"hide_sidebar":    true,
			"token":           token,
			"email":           u.Email,
			"error":           errMsg,
			"mail_configured": h.isMailConfigured(),
		})
		return
	}

	u, err := h.Auth.ConsumePasswordResetToken(token, password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidResetToken) {
			h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
				"hide_sidebar":    true,
				"invalid":         true,
				"mail_configured": h.isMailConfigured(),
			})
			return
		}
		h.renderStatus(w, r, http.StatusInternalServerError, "reset_password.html", "", map[string]any{
			"hide_sidebar":    true,
			"token":           token,
			"error":           "Could not update password. Please try again.",
			"mail_configured": h.isMailConfigured(),
		})
		return
	}

	slog.Info("password reset completed via email", "user_id", u.ID)
	setFlash(w, r, "success", "Password updated. Sign in with your new password.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
}

// --- File-Based Emergency Recovery (<DataDir>/.recovery) ---

type recoveryUserOption struct {
	ID               string
	Name             string
	Email            string
	Role             string
	Locked           bool
	TwoFactorEnabled bool
}

func (h *Handler) recoveryDataDir() string {
	if h.Config == nil {
		return ""
	}
	return strings.TrimSpace(h.Config.DataDir)
}

func loadActiveRecoveryFile(dataDir string, now time.Time) (code string, filePath string, mtime time.Time, err error) {
	if dataDir == "" {
		return "", "", time.Time{}, os.ErrNotExist
	}
	filePath = filepath.Join(dataDir, recoveryFileName)
	fi, err := os.Lstat(filePath)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if !fi.Mode().IsRegular() {
		return "", filePath, fi.ModTime(), errRecoveryFileInvalid
	}
	if fi.Size() <= 0 || fi.Size() > recoveryMaxFileBytes {
		return "", filePath, fi.ModTime(), errRecoveryFileInvalid
	}
	mtime = fi.ModTime()
	if now.Sub(mtime) > recoveryFileTTL || mtime.Sub(now) > recoveryFutureSkew {
		return "", filePath, mtime, errRecoveryFileExpired
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return "", filePath, mtime, err
	}
	code = strings.TrimSpace(string(raw))
	if len(code) < recoveryMinCodeLen || strings.ContainsAny(code, "\r\n") {
		return "", filePath, mtime, errRecoveryFileInvalid
	}
	return code, filePath, mtime, nil
}

func recordFailedRecoveryAttempt(dataDir, recoveryPath string, mtime time.Time) (exhausted bool) {
	attemptsPath := filepath.Join(dataDir, recoveryAttemptsFileName)
	mtimeTag := strconv.FormatInt(mtime.UnixNano(), 10)
	count := 0
	if raw, err := os.ReadFile(attemptsPath); err == nil {
		parts := strings.SplitN(strings.TrimSpace(string(raw)), ":", 2)
		if len(parts) == 2 && parts[0] == mtimeTag {
			if n, convErr := strconv.Atoi(parts[1]); convErr == nil && n > 0 {
				count = n
			}
		}
	}
	count++
	if count >= recoveryMaxAttempts {
		if rmErr := os.Remove(recoveryPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("failed to delete exhausted recovery file", "path", recoveryPath, "err", rmErr)
		}
		if rmErr := os.Remove(attemptsPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Debug("failed to delete recovery attempts file", "path", attemptsPath, "err", rmErr)
		}
		slog.Warn("deleted recovery file after too many invalid attempts", "attempts", count)
		return true
	}
	if err := os.WriteFile(attemptsPath, []byte(mtimeTag+":"+strconv.Itoa(count)+"\n"), 0o600); err != nil {
		slog.Warn("failed to persist recovery attempt count", "err", err)
	}
	return false
}

func removeRecoveryFiles(dataDir string) error {
	recoveryPath := filepath.Join(dataDir, recoveryFileName)
	if err := os.Remove(recoveryPath); err != nil {
		return err
	}
	attemptsPath := filepath.Join(dataDir, recoveryAttemptsFileName)
	if err := os.Remove(attemptsPath); err != nil && !os.IsNotExist(err) {
		slog.Debug("failed to remove recovery attempts file", "err", err)
	}
	return nil
}

func (h *Handler) signRecoveryGrant(code string, now time.Time) string {
	exp := now.UTC().Add(recoveryGrantTTL).Unix()
	expStr := strconv.FormatInt(exp, 10)
	return expStr + "." + h.computeRecoveryGrantMAC(code, expStr)
}

func (h *Handler) verifyRecoveryGrant(code, grant string, now time.Time) bool {
	parts := strings.SplitN(strings.TrimSpace(grant), ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.UTC().Unix() > exp {
		return false
	}
	expected := h.computeRecoveryGrantMAC(code, parts[0])
	return hmac.Equal([]byte(parts[1]), []byte(expected))
}

func (h *Handler) computeRecoveryGrantMAC(code, expStr string) string {
	codeSum := sha256.Sum256([]byte(code))
	secret := ""
	if h.Config != nil {
		secret = h.Config.SessionSecret
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("recovery-grant:"))
	mac.Write([]byte(hex.EncodeToString(codeSum[:])))
	mac.Write([]byte(":"))
	mac.Write([]byte(expStr))
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *Handler) listRecoveryHumanUsers() ([]recoveryUserOption, error) {
	users, err := h.Auth.ListUsers()
	if err != nil {
		return nil, err
	}
	out := make([]recoveryUserOption, 0, len(users))
	for _, u := range users {
		if u.IsServiceAccount() {
			continue
		}
		out = append(out, recoveryUserOption{
			ID:               u.ID,
			Name:             u.EffectiveName(),
			Email:            u.Email,
			Role:             u.Role,
			Locked:           auth.IsUserLocked(u),
			TwoFactorEnabled: u.TwoFactorEnabled,
		})
	}
	return out, nil
}

func (h *Handler) handleFileRecoveryGet(w http.ResponseWriter, r *http.Request) {
	if _, _, _, err := loadActiveRecoveryFile(h.recoveryDataDir(), time.Now()); err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("ignoring inactive recovery file", "err", err)
		}
		http.NotFound(w, r)
		return
	}
	h.render(w, r, "recovery.html", "", map[string]any{
		"hide_sidebar": true,
		"step":         "verify",
	})
}

func (h *Handler) handleFileRecoveryVerify(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	dataDir := h.recoveryDataDir()
	expectedCode, filePath, mtime, err := loadActiveRecoveryFile(dataDir, now)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("ignoring inactive recovery file on verify", "err", err)
		}
		http.NotFound(w, r)
		return
	}
	if !h.allowAuthRate(r, "recovery") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        "Too many recovery attempts. Please wait a moment and try again.",
		})
		return
	}

	submitted := strings.TrimSpace(r.FormValue("code"))
	if subtle.ConstantTimeCompare([]byte(submitted), []byte(expectedCode)) != 1 {
		if recordFailedRecoveryAttempt(dataDir, filePath, mtime) {
			h.renderStatus(w, r, http.StatusForbidden, "recovery.html", "", map[string]any{
				"hide_sidebar": true,
				"step":         "exhausted",
			})
			return
		}
		h.renderStatus(w, r, http.StatusUnauthorized, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        "Invalid recovery code.",
		})
		return
	}

	users, err := h.listRecoveryHumanUsers()
	if err != nil || len(users) == 0 {
		h.renderStatus(w, r, http.StatusInternalServerError, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        "Could not load user accounts.",
		})
		return
	}

	grant := h.signRecoveryGrant(expectedCode, now)
	h.render(w, r, "recovery.html", "", map[string]any{
		"hide_sidebar":   true,
		"step":           "apply",
		"recovery_grant": grant,
		"users":          users,
	})
}

func (h *Handler) handleFileRecoveryApply(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	dataDir := h.recoveryDataDir()
	expectedCode, _, _, err := loadActiveRecoveryFile(dataDir, now)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !h.allowAuthRate(r, "recovery") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        "Too many recovery attempts. Please wait a moment and try again.",
		})
		return
	}

	grant := strings.TrimSpace(r.FormValue("recovery_grant"))
	if !h.verifyRecoveryGrant(expectedCode, grant, now) {
		h.renderStatus(w, r, http.StatusUnauthorized, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        "Recovery verification expired. Enter the recovery code again.",
		})
		return
	}

	users, err := h.listRecoveryHumanUsers()
	if err != nil {
		http.Error(w, "Failed to load users", http.StatusInternalServerError)
		return
	}

	renderApplyErr := func(status int, msg string, selectedID string) {
		h.renderStatus(w, r, status, "recovery.html", "", map[string]any{
			"hide_sidebar":     true,
			"step":             "apply",
			"recovery_grant":   grant,
			"users":            users,
			"selected_user_id": selectedID,
			"error":            msg,
		})
	}

	userID := strings.TrimSpace(r.FormValue("user_id"))
	target, err := h.Auth.GetUserByID(userID)
	if err != nil || target == nil || target.IsServiceAccount() {
		renderApplyErr(http.StatusBadRequest, "Please select a valid user account.", userID)
		return
	}

	newPassword := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	unlock := r.FormValue("unlock") == "1"
	disable2FA := r.FormValue("disable_2fa") == "1"

	if newPassword != "" {
		if len(newPassword) < 8 {
			renderApplyErr(http.StatusBadRequest, "Password must be at least 8 characters.", userID)
			return
		}
		if newPassword != confirm {
			renderApplyErr(http.StatusBadRequest, "Passwords do not match.", userID)
			return
		}
	}
	if newPassword == "" && !unlock && !disable2FA {
		renderApplyErr(http.StatusBadRequest, "Choose at least one recovery action (new password, unlock, or disable 2FA).", userID)
		return
	}

	// Fail closed: remove the one-time .recovery file before applying changes so it cannot be replayed.
	if err := removeRecoveryFiles(dataDir); err != nil {
		slog.Error("refusing recovery apply because .recovery file could not be deleted", "err", err)
		renderApplyErr(http.StatusInternalServerError, "Could not delete the .recovery file automatically. Check file permissions and remove it manually before retrying.", userID)
		return
	}

	var applied []string
	if newPassword != "" {
		if err := h.Auth.ResetPassword(target.ID, newPassword); err != nil {
			slog.Error("file recovery password reset failed", "user_id", target.ID, "err", err)
			setFlash(w, r, "error", "Recovery file was consumed, but password update failed. Upload a new .recovery file to retry.")
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
			return
		}
		applied = append(applied, "password updated")
		if unlock {
			applied = append(applied, "lockout cleared")
		}
	} else if unlock {
		if err := h.Auth.ClearLoginAttempts(target.ID); err != nil {
			slog.Error("file recovery unlock failed", "user_id", target.ID, "err", err)
			setFlash(w, r, "error", "Recovery file was consumed, but unlocking the account failed. Upload a new .recovery file to retry.")
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
			return
		}
		applied = append(applied, "lockout cleared")
	}

	if disable2FA {
		if err := h.Auth.DisableTOTP(target.ID); err != nil {
			slog.Error("file recovery disable 2FA failed", "user_id", target.ID, "err", err)
			setFlash(w, r, "error", "Recovery file was consumed, but disabling 2FA failed. Upload a new .recovery file to retry.")
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
			return
		}
		if err := h.Auth.RevokeUserSessions(target.ID); err != nil {
			slog.Warn("failed to revoke sessions after file recovery 2FA disable", "user_id", target.ID, "err", err)
		}
		applied = append(applied, "2FA disabled")
	}

	slog.Info("account recovery applied via .recovery file",
		"user_id", target.ID,
		"actions", strings.Join(applied, ","),
	)
	setFlash(w, r, "success", fmt.Sprintf("Account recovery completed for %s (%s). The .recovery file has been deleted.", target.Email, strings.Join(applied, ", ")))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
}

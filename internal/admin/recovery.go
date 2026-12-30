package admin

import (
	"context"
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
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/mail"
)

const (
	recoveryFileName         = ".recovery"
	recoveryAttemptsFileName = ".recovery.attempts"
	recoveryLockFileName     = ".recovery.lock"
	recoveryFileTTL          = 30 * time.Minute
	recoveryFutureSkew       = 5 * time.Minute
	recoveryMinCodeLen       = 24
	recoveryMaxFileBytes     = 4096
	recoveryMaxAttempts      = 5
	recoveryGrantTTL         = 10 * time.Minute
	recoveryLockRetryWait    = 25 * time.Millisecond
	recoveryLockTimeout      = 2 * time.Second
	recoveryLockStaleAfter   = 5 * time.Second

	emailResetWindow       = 10 * time.Minute
	emailResetMaxPerWindow = 3
	emailResetSendTimeout  = 15 * time.Second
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
		limiter = core.NewStrictRateLimiter(emailResetMaxPerWindow, emailResetWindow, 10000)
		h.resetEmailLimiter = limiter
	}
	resetEmailLimiterMu.Unlock()
	return limiter.Allow(strings.ToLower(strings.TrimSpace(email)))
}

func (h *Handler) isMailConfigured() bool {
	return h.Mail != nil && h.Mail.IsConfigured()
}

// canonicalAppOrigin validates cfg.AppURL as a trusted HTTP(S) origin without
// userinfo, query string, or fragment. Recovery links never fall back to an
// unvalidated incoming Host header.
func canonicalAppOrigin(cfg *core.Config) (origin string, appPath string, ok bool) {
	if cfg == nil {
		return "", "", false
	}
	raw := strings.TrimSpace(cfg.AppURL)
	if raw == "" {
		return "", "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", "", false
	}
	if strings.ContainsAny(parsed.Host, " \t\r\n/@\\") {
		return "", "", false
	}
	return scheme + "://" + parsed.Host, strings.TrimRight(parsed.Path, "/"), true
}

func (h *Handler) isEmailPasswordResetAvailable() bool {
	if !h.isMailConfigured() {
		return false
	}
	_, _, ok := canonicalAppOrigin(h.Config)
	return ok
}

func (h *Handler) reqTranslator(r *http.Request) i18n.Translator {
	return h.locales.translator(h.adminLanguage(r))
}

func (h *Handler) recipientTranslator(r *http.Request, u *auth.User) i18n.Translator {
	supported := h.locales.languages()
	if u != nil && u.AdminLocale != "" && u.AdminLocale != "auto" {
		if code := i18n.Normalize(u.AdminLocale); supported[code] != "" {
			return h.locales.translator(code)
		}
	}
	if h.Site != nil {
		if code := i18n.Normalize(h.Site.Info().AdminLocale); supported[code] != "" {
			return h.locales.translator(code)
		}
	}
	return h.locales.translator(h.adminLanguage(r))
}

func localizedPasswordValidationError(tr i18n.Translator, err error) string {
	switch {
	case errors.Is(err, auth.ErrPasswordTooLong):
		return tr.Text("auth.err_password_too_long", nil)
	default:
		return tr.Text("auth.err_password_too_short", nil)
	}
}

func (h *Handler) registerRecoveryRoutes(
	mux *http.ServeMux,
	wrap func(http.Handler) http.Handler,
) {
	// Email-based password reset (active only when outbound mail and canonical APP_URL are configured)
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
	if !h.isEmailPasswordResetAvailable() {
		tr := h.reqTranslator(r)
		setFlash(w, r, "error", tr.Text("auth.forgot_unavailable", nil))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	h.render(w, r, "forgot_password.html", "", map[string]any{
		"hide_sidebar": true,
	})
}

func (h *Handler) handleForgotPasswordPost(w http.ResponseWriter, r *http.Request) {
	tr := h.reqTranslator(r)
	if !h.isEmailPasswordResetAvailable() {
		setFlash(w, r, "error", tr.Text("auth.forgot_unavailable", nil))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	email := strings.TrimSpace(strings.ToLower(r.FormValue("email")))
	if !h.allowAuthRate(r, "forgot-password") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "forgot_password.html", "", map[string]any{
			"hide_sidebar": true,
			"email":        email,
			"error":        tr.Text("auth.err_rate_limit", nil),
		})
		return
	}
	if email == "" || !mail.IsValidEmail(email) {
		h.renderStatus(w, r, http.StatusBadRequest, "forgot_password.html", "", map[string]any{
			"hide_sidebar": true,
			"email":        email,
			"error":        tr.Text("auth.err_invalid_email", nil),
		})
		return
	}

	// Always render the same generic confirmation to prevent account enumeration.
	if h.allowEmailResetRate(email) {
		h.maybeSendPasswordResetEmail(r, email)
	}

	h.render(w, r, "forgot_password.html", "", map[string]any{
		"hide_sidebar": true,
		"sent":         true,
	})
}

func (h *Handler) maybeSendPasswordResetEmail(r *http.Request, email string) {
	u, err := h.Auth.GetUserByEmail(email)
	if err != nil {
		if !errors.Is(err, auth.ErrUserNotFound) {
			slog.Warn("failed to look up user for password reset", "err", err)
		}
		return
	}
	if u.IsServiceAccount() {
		return
	}
	// DB-backed per-account throttling works consistently across CGI and multi-worker FastCGI.
	recentCount, err := h.Auth.CountRecentPasswordResetTokens(u.ID, time.Now().UTC().Add(-emailResetWindow))
	if err != nil {
		slog.Warn("failed to check recent password reset token count", "user_id", u.ID, "err", err)
		return
	}
	if recentCount >= emailResetMaxPerWindow {
		return
	}

	rawToken, user, err := h.Auth.CreatePasswordResetToken(email, auth.PasswordResetTokenTTL)
	if err != nil || user == nil {
		if err != nil && !errors.Is(err, auth.ErrUserNotFound) && !errors.Is(err, auth.ErrServiceAccountLogin) {
			slog.Warn("failed to create password reset token", "err", err)
		}
		return
	}
	resetURL, ok := h.buildResetPasswordURL(r, rawToken)
	if !ok {
		slog.Warn("cannot build canonical password reset URL because APP_URL is invalid", "user_id", user.ID)
		return
	}

	siteName := ""
	if h.Site != nil {
		siteName = strings.TrimSpace(h.Site.Info().Name)
	}
	if siteName == "" {
		siteName = "TypeDock"
	}

	mailTr := h.recipientTranslator(r, user)
	vars := map[string]any{
		"site_name": siteName,
		"email":     user.Email,
		"url":       resetURL,
	}
	sendCtx, cancel := context.WithTimeout(r.Context(), emailResetSendTimeout)
	defer cancel()
	if sendErr := h.Mail.SendContext(sendCtx, mail.Message{
		To:      []string{user.Email},
		Subject: mailTr.Text("auth.reset_email_subject", vars),
		Body:    mailTr.Text("auth.reset_email_body", vars),
	}); sendErr != nil {
		slog.Warn("failed to send password reset email", "user_id", user.ID, "err", sendErr)
	}
}

func (h *Handler) buildResetPasswordURL(r *http.Request, rawToken string) (string, bool) {
	origin, appPath, ok := canonicalAppOrigin(h.Config)
	if !ok {
		return "", false
	}
	resetPath := core.URL(r.Context(), "/admin/reset-password")
	if core.BasePath(r.Context()) == "" && appPath != "" {
		resetPath = appPath + resetPath
	}
	return origin + resetPath + "?token=" + url.QueryEscape(rawToken), true
}

func (h *Handler) handleResetPasswordGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	u, err := h.Auth.VerifyPasswordResetToken(token)
	if err != nil || u == nil {
		h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
			"hide_sidebar":        true,
			"invalid":             true,
			"email_reset_enabled": h.isEmailPasswordResetAvailable(),
		})
		return
	}
	h.render(w, r, "reset_password.html", "", map[string]any{
		"hide_sidebar":        true,
		"token":               token,
		"email":               u.Email,
		"email_reset_enabled": h.isEmailPasswordResetAvailable(),
	})
}

func (h *Handler) handleResetPasswordPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	tr := h.reqTranslator(r)
	token := strings.TrimSpace(r.FormValue("token"))
	emailResetEnabled := h.isEmailPasswordResetAvailable()
	if !h.allowAuthRate(r, "reset-password") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "reset_password.html", "", map[string]any{
			"hide_sidebar":        true,
			"token":               token,
			"error":               tr.Text("auth.err_rate_limit", nil),
			"email_reset_enabled": emailResetEnabled,
		})
		return
	}

	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	pwErr := auth.ValidatePassword(password)
	if pwErr != nil || password != confirm {
		u, err := h.Auth.VerifyPasswordResetToken(token)
		if err != nil || u == nil {
			h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
				"hide_sidebar":        true,
				"invalid":             true,
				"email_reset_enabled": emailResetEnabled,
			})
			return
		}
		errMsg := tr.Text("auth.err_password_mismatch", nil)
		if pwErr != nil {
			errMsg = localizedPasswordValidationError(tr, pwErr)
		}
		h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
			"hide_sidebar":        true,
			"token":               token,
			"email":               u.Email,
			"error":               errMsg,
			"email_reset_enabled": emailResetEnabled,
		})
		return
	}

	u, err := h.Auth.ConsumePasswordResetToken(token, password)
	if err != nil {
		var cleanupErr *auth.CleanupError
		if errors.As(err, &cleanupErr) && u != nil {
			slog.Warn("password reset saved but post-update cleanup failed", "user_id", u.ID, "err", cleanupErr)
			setFlash(w, r, "error", tr.Text("auth.reset_partial_cleanup_warning", nil))
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
			return
		}
		if errors.Is(err, auth.ErrInvalidResetToken) {
			h.renderStatus(w, r, http.StatusBadRequest, "reset_password.html", "", map[string]any{
				"hide_sidebar":        true,
				"invalid":             true,
				"email_reset_enabled": emailResetEnabled,
			})
			return
		}
		if errors.Is(err, auth.ErrConcurrentPasswordReset) {
			h.renderStatus(w, r, http.StatusConflict, "reset_password.html", "", map[string]any{
				"hide_sidebar":        true,
				"invalid":             true,
				"error":               tr.Text("auth.err_concurrent_reset", nil),
				"email_reset_enabled": emailResetEnabled,
			})
			return
		}
		slog.Error("password reset failed", "err", err)
		h.renderStatus(w, r, http.StatusInternalServerError, "reset_password.html", "", map[string]any{
			"hide_sidebar":        true,
			"token":               token,
			"error":               tr.Text("auth.err_password_update_failed", nil),
			"email_reset_enabled": emailResetEnabled,
		})
		return
	}

	slog.Info("password reset completed via email", "user_id", u.ID)
	setFlash(w, r, "success", tr.Text("auth.reset_success", nil))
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

// withRecoveryLock acquires a portable cross-process lock file (<DataDir>/.recovery.lock)
// using O_CREATE|O_EXCL so CGI and multi-worker FastCGI processes serialize recovery
// attempt accounting and single-use consumption across all OS targets.
func withRecoveryLock(dataDir string, fn func() error) error {
	if dataDir == "" {
		return errors.New("recovery data directory is not configured")
	}
	lockPath := filepath.Join(dataDir, recoveryLockFileName)
	deadline := time.Now().Add(recoveryLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			closeErr := f.Close()
			if closeErr != nil {
				slog.Debug("close recovery lock file failed", "err", closeErr)
			}
			defer func() {
				if rmErr := os.Remove(lockPath); rmErr != nil && !os.IsNotExist(rmErr) {
					slog.Warn("remove recovery lock file failed", "err", rmErr)
				}
			}()
			return fn()
		}
		if !os.IsExist(err) {
			return fmt.Errorf("acquire recovery lock: %w", err)
		}
		if fi, statErr := os.Stat(lockPath); statErr == nil && time.Since(fi.ModTime()) > recoveryLockStaleAfter {
			if rmErr := os.Remove(lockPath); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Debug("remove stale recovery lock failed", "err", rmErr)
			}
			continue
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for recovery lock")
		}
		time.Sleep(recoveryLockRetryWait)
	}
}

func recordFailedRecoveryAttempt(dataDir, recoveryPath string, mtime time.Time) (exhausted bool, deleted bool, err error) {
	lockErr := withRecoveryLock(dataDir, func() error {
		attemptsPath := filepath.Join(dataDir, recoveryAttemptsFileName)
		mtimeTag := strconv.FormatInt(mtime.UnixNano(), 10)
		count := 0
		if raw, readErr := os.ReadFile(attemptsPath); readErr == nil {
			parts := strings.SplitN(strings.TrimSpace(string(raw)), ":", 2)
			if len(parts) == 2 && parts[0] == mtimeTag {
				if n, convErr := strconv.Atoi(parts[1]); convErr == nil && n > 0 {
					count = n
				}
			}
		} else if !os.IsNotExist(readErr) {
			return fmt.Errorf("read recovery attempts: %w", readErr)
		}

		count++
		if count >= recoveryMaxAttempts {
			exhausted = true
			if rmErr := os.Remove(recoveryPath); rmErr != nil && !os.IsNotExist(rmErr) {
				deleted = false
				// Still persist the exhausted counter so subsequent attempts do not reset.
				if writeErr := os.WriteFile(attemptsPath, []byte(mtimeTag+":"+strconv.Itoa(count)+"\n"), 0o600); writeErr != nil {
					slog.Warn("failed to persist exhausted recovery attempt count", "err", writeErr)
				}
				return fmt.Errorf("delete exhausted recovery file: %w", rmErr)
			}
			deleted = true
			if rmErr := os.Remove(attemptsPath); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Debug("failed to delete recovery attempts file", "path", attemptsPath, "err", rmErr)
			}
			slog.Warn("deleted recovery file after too many invalid attempts", "attempts", count)
			return nil
		}

		if writeErr := os.WriteFile(attemptsPath, []byte(mtimeTag+":"+strconv.Itoa(count)+"\n"), 0o600); writeErr != nil {
			return fmt.Errorf("persist recovery attempts: %w", writeErr)
		}
		return nil
	})
	return exhausted, deleted, lockErr
}

func isRecoveryAttemptsExhausted(dataDir string, mtime time.Time) bool {
	attemptsPath := filepath.Join(dataDir, recoveryAttemptsFileName)
	raw, err := os.ReadFile(attemptsPath)
	if err != nil {
		return false
	}
	parts := strings.SplitN(strings.TrimSpace(string(raw)), ":", 2)
	if len(parts) != 2 || parts[0] != strconv.FormatInt(mtime.UnixNano(), 10) {
		return false
	}
	n, err := strconv.Atoi(parts[1])
	return err == nil && n >= recoveryMaxAttempts
}

func removeRecoveryFiles(dataDir string) error {
	return withRecoveryLock(dataDir, func() error {
		recoveryPath := filepath.Join(dataDir, recoveryFileName)
		if err := os.Remove(recoveryPath); err != nil {
			return err
		}
		attemptsPath := filepath.Join(dataDir, recoveryAttemptsFileName)
		if err := os.Remove(attemptsPath); err != nil && !os.IsNotExist(err) {
			slog.Debug("failed to remove recovery attempts file", "err", err)
		}
		return nil
	})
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
	if !h.allowsFileRecovery() {
		http.Error(w, fmt.Sprintf("File-based .recovery is not supported in %s mode. Use email password reset or run `-cli user`.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	dataDir := h.recoveryDataDir()
	_, _, mtime, err := loadActiveRecoveryFile(dataDir, time.Now())
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("ignoring inactive recovery file", "err", err)
		}
		http.NotFound(w, r)
		return
	}
	if isRecoveryAttemptsExhausted(dataDir, mtime) {
		tr := h.reqTranslator(r)
		h.renderStatus(w, r, http.StatusForbidden, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "exhausted",
			"error":        tr.Text("auth.recovery_exhausted_delete_failed", nil),
		})
		return
	}
	h.render(w, r, "recovery.html", "", map[string]any{
		"hide_sidebar": true,
		"step":         "verify",
	})
}

func (h *Handler) handleFileRecoveryVerify(w http.ResponseWriter, r *http.Request) {
	if !h.allowsFileRecovery() {
		http.Error(w, fmt.Sprintf("File-based .recovery is not supported in %s mode. Use email password reset or run `-cli user`.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	tr := h.reqTranslator(r)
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
	if isRecoveryAttemptsExhausted(dataDir, mtime) {
		h.renderStatus(w, r, http.StatusForbidden, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "exhausted",
			"error":        tr.Text("auth.recovery_exhausted_delete_failed", nil),
		})
		return
	}
	if !h.allowAuthRate(r, "recovery") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        tr.Text("auth.err_rate_limit", nil),
		})
		return
	}

	submitted := strings.TrimSpace(r.FormValue("code"))
	if subtle.ConstantTimeCompare([]byte(submitted), []byte(expectedCode)) != 1 {
		exhausted, deleted, attemptErr := recordFailedRecoveryAttempt(dataDir, filePath, mtime)
		if exhausted {
			if !deleted || attemptErr != nil {
				slog.Error("recovery attempts exhausted but failed to delete .recovery file", "err", attemptErr)
				h.renderStatus(w, r, http.StatusForbidden, "recovery.html", "", map[string]any{
					"hide_sidebar": true,
					"step":         "exhausted",
					"error":        tr.Text("auth.recovery_exhausted_delete_failed", nil),
				})
				return
			}
			h.renderStatus(w, r, http.StatusForbidden, "recovery.html", "", map[string]any{
				"hide_sidebar":      true,
				"step":              "exhausted",
				"exhausted_deleted": true,
			})
			return
		}
		if attemptErr != nil {
			slog.Error("failed to record recovery attempt", "err", attemptErr)
			h.renderStatus(w, r, http.StatusInternalServerError, "recovery.html", "", map[string]any{
				"hide_sidebar": true,
				"step":         "verify",
				"error":        tr.Text("auth.recovery_attempt_persist_error", nil),
			})
			return
		}
		h.renderStatus(w, r, http.StatusUnauthorized, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        tr.Text("auth.recovery_invalid_code", nil),
		})
		return
	}

	users, err := h.listRecoveryHumanUsers()
	if err != nil || len(users) == 0 {
		h.renderStatus(w, r, http.StatusInternalServerError, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        tr.Text("auth.recovery_load_users_error", nil),
		})
		return
	}

	grant := h.signRecoveryGrant(expectedCode, now)
	h.render(w, r, "recovery.html", "", map[string]any{
		"hide_sidebar":        true,
		"step":                "apply",
		"recovery_grant":      grant,
		"users":               users,
		"unlock_checked":      true,
		"disable_2fa_checked": false,
	})
}

func (h *Handler) handleFileRecoveryApply(w http.ResponseWriter, r *http.Request) {
	if !h.allowsFileRecovery() {
		http.Error(w, fmt.Sprintf("File-based .recovery is not supported in %s mode. Use email password reset or run `-cli user`.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	tr := h.reqTranslator(r)
	now := time.Now()
	dataDir := h.recoveryDataDir()
	expectedCode, _, mtime, err := loadActiveRecoveryFile(dataDir, now)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if isRecoveryAttemptsExhausted(dataDir, mtime) {
		h.renderStatus(w, r, http.StatusForbidden, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "exhausted",
			"error":        tr.Text("auth.recovery_exhausted_delete_failed", nil),
		})
		return
	}
	if !h.allowAuthRate(r, "recovery") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        tr.Text("auth.err_rate_limit", nil),
		})
		return
	}

	grant := strings.TrimSpace(r.FormValue("recovery_grant"))
	if !h.verifyRecoveryGrant(expectedCode, grant, now) {
		h.renderStatus(w, r, http.StatusUnauthorized, "recovery.html", "", map[string]any{
			"hide_sidebar": true,
			"step":         "verify",
			"error":        tr.Text("auth.recovery_grant_expired", nil),
		})
		return
	}

	users, err := h.listRecoveryHumanUsers()
	if err != nil {
		http.Error(w, "Failed to load users", http.StatusInternalServerError)
		return
	}

	userID := strings.TrimSpace(r.FormValue("user_id"))
	newPassword := r.FormValue("password")
	confirm := r.FormValue("password_confirm")
	unlock := r.FormValue("unlock") == "1"
	disable2FA := r.FormValue("disable_2fa") == "1"

	renderApplyErr := func(status int, msg string) {
		h.renderStatus(w, r, status, "recovery.html", "", map[string]any{
			"hide_sidebar":        true,
			"step":                "apply",
			"recovery_grant":      grant,
			"users":               users,
			"selected_user_id":    userID,
			"unlock_checked":      unlock,
			"disable_2fa_checked": disable2FA,
			"error":               msg,
		})
	}

	target, err := h.Auth.GetUserByID(userID)
	if err != nil || target == nil || target.IsServiceAccount() {
		renderApplyErr(http.StatusBadRequest, tr.Text("auth.recovery_select_valid_user", nil))
		return
	}

	if newPassword != "" {
		if pwErr := auth.ValidatePassword(newPassword); pwErr != nil {
			renderApplyErr(http.StatusBadRequest, localizedPasswordValidationError(tr, pwErr))
			return
		}
		if newPassword != confirm {
			renderApplyErr(http.StatusBadRequest, tr.Text("auth.err_password_mismatch", nil))
			return
		}
	}
	if newPassword == "" && !unlock && !disable2FA {
		renderApplyErr(http.StatusBadRequest, tr.Text("auth.recovery_choose_action", nil))
		return
	}

	// Fail closed: remove the one-time .recovery file before applying changes so it cannot be replayed.
	if err := removeRecoveryFiles(dataDir); err != nil {
		slog.Error("refusing recovery apply because .recovery file could not be deleted", "err", err)
		renderApplyErr(http.StatusInternalServerError, tr.Text("auth.recovery_delete_failed", nil))
		return
	}

	var applied []string
	var primaryErrs []error
	var cleanupErrs []error
	sessionsAlreadyRevoked := false

	if newPassword != "" {
		if err := h.Auth.ResetPassword(target.ID, newPassword); err != nil {
			var cleanupErr *auth.CleanupError
			if errors.As(err, &cleanupErr) {
				applied = append(applied, tr.Text("auth.recovery_action_password", nil))
				if unlock {
					applied = append(applied, tr.Text("auth.recovery_action_unlock", nil))
				}
				cleanupErrs = append(cleanupErrs, cleanupErr)
				sessionsAlreadyRevoked = true
			} else {
				slog.Error("file recovery password reset failed", "user_id", target.ID, "err", err)
				primaryErrs = append(primaryErrs, err)
			}
		} else {
			applied = append(applied, tr.Text("auth.recovery_action_password", nil))
			if unlock {
				applied = append(applied, tr.Text("auth.recovery_action_unlock", nil))
			}
			sessionsAlreadyRevoked = true
		}
	} else if unlock {
		if err := h.Auth.ClearLoginAttempts(target.ID); err != nil {
			slog.Error("file recovery unlock failed", "user_id", target.ID, "err", err)
			primaryErrs = append(primaryErrs, err)
		} else {
			applied = append(applied, tr.Text("auth.recovery_action_unlock", nil))
		}
	}

	if disable2FA {
		if err := h.Auth.DisableTOTP(target.ID); err != nil {
			slog.Error("file recovery disable 2FA failed", "user_id", target.ID, "err", err)
			primaryErrs = append(primaryErrs, err)
		} else {
			applied = append(applied, tr.Text("auth.recovery_action_disable_2fa", nil))
		}
	}

	// Consistently revoke all active sessions for every successful emergency recovery action.
	if len(applied) > 0 && !sessionsAlreadyRevoked {
		if err := h.Auth.RevokeUserSessions(target.ID); err != nil {
			slog.Warn("failed to revoke sessions after file recovery", "user_id", target.ID, "err", err)
			cleanupErrs = append(cleanupErrs, err)
		}
	}

	actionsSummary := strings.Join(applied, ", ")
	slog.Info("account recovery processed via .recovery file",
		"user_id", target.ID,
		"actions", actionsSummary,
		"primary_errors", len(primaryErrs),
		"cleanup_errors", len(cleanupErrs),
	)

	if len(primaryErrs) > 0 {
		if len(applied) > 0 {
			setFlash(w, r, "error", tr.Text("auth.recovery_partial_error", map[string]any{
				"email":   target.Email,
				"actions": actionsSummary,
			}))
		} else {
			setFlash(w, r, "error", tr.Text("auth.recovery_failed_consumed", nil))
		}
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}

	if len(cleanupErrs) > 0 {
		setFlash(w, r, "error", tr.Text("auth.recovery_cleanup_warning", map[string]any{
			"email":   target.Email,
			"actions": actionsSummary,
		}))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}

	setFlash(w, r, "success", tr.Text("auth.recovery_success", map[string]any{
		"email":   target.Email,
		"actions": actionsSummary,
	}))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
}

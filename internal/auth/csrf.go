package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

const (
	CSRFCookieName        = "typedock_csrf"
	CSRFFormField         = "_csrf_token"
	CSRFHeaderName        = "X-CSRF-Token"
	maxCSRFMultipartBytes = 64 << 20
	maxCSRFFormBytes      = 8 << 20
)

type authCtxKey int

const (
	ctxKeyUser authCtxKey = iota + 1
	ctxKeyCSRF
	ctxKeyTwoFAVerified
)

// CurrentUser returns the authenticated user from ctx, or nil if unauthenticated.
func CurrentUser(ctx context.Context) *User {
	if u, ok := ctx.Value(ctxKeyUser).(*User); ok {
		return u
	}
	return nil
}

// TwoFactorVerified reports whether the current session has completed 2FA verification.
// Fails closed (returns false) when the verification state is not present in ctx.
func TwoFactorVerified(ctx context.Context) bool {
	if v, ok := ctx.Value(ctxKeyTwoFAVerified).(bool); ok {
		return v
	}
	return false
}

// WithTwoFactorVerified explicitly sets the 2FA verification flag on ctx (useful in tests).
func WithTwoFactorVerified(ctx context.Context, verified bool) context.Context {
	return context.WithValue(ctx, ctxKeyTwoFAVerified, verified)
}

// CSRFToken returns the active CSRF token for the current request.
func CSRFToken(ctx context.Context) string {
	if tok, ok := ctx.Value(ctxKeyCSRF).(string); ok {
		return tok
	}
	return ""
}

// WithUser attaches u to ctx (useful in tests and middleware).
func WithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, ctxKeyUser, u)
}

// SessionMiddleware resolves the session cookie and attaches the user and 2FA status to context.
func SessionMiddleware(svc *Service) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, _, verified, err := svc.AuthenticateRequestFull(r)
			if err == nil && u != nil {
				ctx := context.WithValue(r.Context(), ctxKeyUser, u)
				ctx = context.WithValue(ctx, ctxKeyTwoFAVerified, verified)
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func writeCSRFError(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/admin/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(419)
		if _, err := w.Write([]byte(`{"error":"CSRF token mismatch"}`)); err != nil {
			slog.Debug("write csrf error response failed", "err", err)
		}
		return
	}
	http.Error(w, "CSRF token mismatch", 419)
}

// CSRFMiddleware ensures a signed CSRF cookie exists, exposes the token via auth.CSRFToken(ctx),
// and validates mutating requests (POST, PUT, PATCH, DELETE) against `_csrf_token` or `X-CSRF-Token`.
func CSRFMiddleware(secret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if r.MultipartForm != nil {
					_ = r.MultipartForm.RemoveAll()
				}
			}()

			existingToken := readValidCSRFCookie(r, secret)
			token := existingToken
			if token == "" {
				var err error
				token, err = generateSignedCSRF(secret)
				if err == nil {
					setCSRFCookie(w, r, token)
				}
			}

			if isMutatingMethod(r.Method) {
				// Reject mutating requests lacking a pre-existing valid CSRF cookie BEFORE
				// reading or parsing any multipart/form request body (prevents pre-auth memory/disk DoS).
				if existingToken == "" || !verifyCSRFRequest(w, r, existingToken) {
					writeCSRFError(w, r)
					return
				}
			}

			r = r.WithContext(context.WithValue(r.Context(), ctxKeyCSRF, token))
			next.ServeHTTP(w, r)
		})
	}
}

// RequireAuth redirects unauthenticated requests to /admin/login (or 401 JSON for API endpoints),
// and redirects sessions awaiting 2FA verification to /admin/login/2fa.
func RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := CurrentUser(r.Context())
		if u == nil {
			if strings.HasPrefix(r.URL.Path, "/admin/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"Unauthorized"}`))
				return
			}
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
			return
		}
		if u.TwoFactorEnabled && !TwoFactorVerified(r.Context()) {
			if strings.HasPrefix(r.URL.Path, "/admin/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"Two-factor verification required"}`))
				return
			}
			http.Redirect(w, r, core.URL(r.Context(), "/admin/login/2fa"), http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequirePermission enforces a specific TypeDock RBAC permission.
func RequirePermission(perm string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := CurrentUser(r.Context())
			if !Can(u, perm) {
				if strings.HasPrefix(r.URL.Path, "/admin/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":"Forbidden"}`))
					return
				}
				http.Error(w, "403 Forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func generateSignedCSRF(secret string) (string, error) {
	nonce, err := randomHex(24)
	if err != nil {
		return "", err
	}
	sig := signCSRF(nonce, secret)
	return nonce + "." + sig, nil
}

func signCSRF(nonce, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("csrf:" + nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

func readValidCSRFCookie(r *http.Request, secret string) string {
	c, err := r.Cookie(CSRFCookieName)
	if err != nil || c.Value == "" {
		return ""
	}
	parts := strings.SplitN(c.Value, ".", 2)
	if len(parts) != 2 || len(parts[0]) < 16 {
		return ""
	}
	expected := signCSRF(parts[0], secret)
	if !hmac.Equal([]byte(parts[1]), []byte(expected)) {
		return ""
	}
	return c.Value
}

func setCSRFCookie(w http.ResponseWriter, r *http.Request, token string) {
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CSRFCookieName,
		Value:    token,
		Path:     cookiePath,
		Expires:  time.Now().UTC().Add(24 * time.Hour),
		HttpOnly: true,
		Secure:   core.IsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func verifyCSRFRequest(w http.ResponseWriter, r *http.Request, cookieToken string) bool {
	if cookieToken == "" {
		return false
	}
	reqToken := r.Header.Get(CSRFHeaderName)
	if reqToken == "" {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err == nil {
			switch strings.ToLower(mediaType) {
			case "multipart/form-data":
				r.Body = http.MaxBytesReader(w, r.Body, maxCSRFMultipartBytes)
				if err := r.ParseMultipartForm(8 << 20); err != nil {
					return false
				}
			case "application/x-www-form-urlencoded":
				r.Body = http.MaxBytesReader(w, r.Body, maxCSRFFormBytes)
				if err := r.ParseForm(); err != nil {
					return false
				}
			}
		}
		// Only accept `_csrf_token` from POST body, never URL query strings.
		reqToken = r.PostFormValue(CSRFFormField)
	}
	if reqToken == "" {
		return false
	}
	return hmac.Equal([]byte(cookieToken), []byte(reqToken))
}

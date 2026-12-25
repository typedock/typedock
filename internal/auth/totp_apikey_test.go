package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTOTPGenerationVerificationAnd2FASession(t *testing.T) {
	database, svc := setupAuthDB(t)
	svc.SetEncryptionKey("test-app-encryption-key-0123456789")
	u, err := svc.CreateUser("totp@example.com", "TOTP User", "password123", "admin", "totp")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	secret, err := GenerateTOTPSecret()
	if err != nil || len(secret) < 16 {
		t.Fatalf("GenerateTOTPSecret: %q %v", secret, err)
	}
	uri := TOTPAuthURI("TypeDock", u.Email, secret)
	if !strings.HasPrefix(uri, "otpauth://totp/") || !strings.Contains(uri, "secret="+secret) {
		t.Fatalf("unexpected otpauth URI: %q", uri)
	}
	qrURI, err := TOTPQRCodeDataURI(uri)
	if err != nil || !strings.HasPrefix(qrURI, "data:image/png;base64,") {
		t.Fatalf("TOTPQRCodeDataURI failed: err=%v prefix=%q", err, qrURI[:min(30, len(qrURI))])
	}
	pngBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(qrURI, "data:image/png;base64,"))
	if err != nil || !bytes.HasPrefix(pngBytes, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		t.Fatalf("TOTPQRCodeDataURI did not decode to valid PNG: err=%v len=%d", err, len(pngBytes))
	}

	now := time.Now().UTC()
	code, err := TOTPCode(secret, now)
	if err != nil || len(code) != 6 {
		t.Fatalf("TOTPCode: %q %v", code, err)
	}
	if !VerifyTOTP(secret, code, now) {
		t.Fatal("expected current TOTP code to verify")
	}
	// ±30s skew accepted
	prevCode, _ := TOTPCode(secret, now.Add(-30*time.Second))
	if !VerifyTOTP(secret, prevCode, now) {
		t.Fatal("expected previous 30s step code to verify")
	}
	if VerifyTOTP(secret, "000000", now) && code != "000000" {
		t.Fatal("expected wrong TOTP code to fail")
	}

	// Pending secret HMAC binding
	sig := svc.SignPendingTOTPSecret(u.ID, secret)
	if !svc.VerifyPendingTOTPSecret(u.ID, secret, sig) {
		t.Fatal("expected valid pending TOTP secret signature to verify")
	}
	if svc.VerifyPendingTOTPSecret(u.ID, "JBSWY3DPEHPK3PXP", sig) {
		t.Fatal("expected tampered TOTP secret to fail signature check")
	}
	if svc.VerifyPendingTOTPSecret("other-user", secret, sig) {
		t.Fatal("expected wrong userID to fail pending TOTP signature check")
	}

	// Reject enabling with wrong code
	if err := svc.EnableTOTP(u.ID, secret, "999999"); err == nil && code != "999999" {
		t.Fatal("expected EnableTOTP to fail with invalid code")
	}
	if err := svc.EnableTOTP(u.ID, secret, code); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}

	// Stored secret must be encrypted at rest in DB, yet GetTOTPSecret returns plaintext.
	var storedRaw string
	if err := database.QueryRow(`SELECT two_factor_secret FROM users WHERE id = ?`, u.ID).Scan(&storedRaw); err != nil {
		t.Fatalf("query stored secret: %v", err)
	}
	if !strings.HasPrefix(storedRaw, totpEncPrefix) || strings.Contains(storedRaw, secret) {
		t.Fatalf("expected encrypted two_factor_secret in DB, got %q", storedRaw)
	}
	gotSecret, gotEnabled, err := svc.GetTOTPSecret(u.ID)
	if err != nil || !gotEnabled || gotSecret != secret {
		t.Fatalf("GetTOTPSecret mismatch: got=(%q,%v,%v)", gotSecret, gotEnabled, err)
	}

	// Refuses to overwrite an already-enabled 2FA secret without disabling first.
	if err := svc.EnableTOTP(u.ID, secret, code); err == nil {
		t.Fatal("expected EnableTOTP to fail when 2FA is already enabled")
	}

	// Replaying the exact same time-step code used for enrollment must be rejected.
	if svc.VerifyUserTOTP(u.ID, code) {
		t.Fatal("expected replay of enrollment TOTP code to be rejected")
	}
	// Next 30s step (within +1 skew window) succeeds once, then its replay is rejected.
	nextCode, _ := TOTPCode(secret, now.Add(30*time.Second))
	if !svc.VerifyUserTOTP(u.ID, nextCode) {
		t.Fatal("expected VerifyUserTOTP to succeed for fresh time step")
	}
	if svc.VerifyUserTOTP(u.ID, nextCode) {
		t.Fatal("expected immediate replay of TOTP code to be rejected")
	}

	// Unverified 2FA session should redirect to /admin/login/2fa in RequireAuth
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/admin/login", nil)
	if _, err := svc.CreateSessionWith2FA(loginRec, loginReq, u.ID, false); err != nil {
		t.Fatalf("CreateSessionWith2FA: %v", err)
	}
	sessCookie := loginRec.Result().Cookies()[0]

	protected := SessionMiddleware(svc)(RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	req1 := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	req1.AddCookie(sessCookie)
	rec1 := httptest.NewRecorder()
	protected.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusFound || rec1.Header().Get("Location") != "/admin/login/2fa" {
		t.Fatalf("expected redirect to /admin/login/2fa, got %d %q", rec1.Code, rec1.Header().Get("Location"))
	}

	// CompleteSession2FA rotates the session token so the old pre-2FA token becomes invalid.
	rotRec := httptest.NewRecorder()
	if err := svc.CompleteSession2FA(rotRec, req1); err != nil {
		t.Fatalf("CompleteSession2FA: %v", err)
	}
	rotatedCookies := rotRec.Result().Cookies()
	if len(rotatedCookies) == 0 || rotatedCookies[0].Value == sessCookie.Value {
		t.Fatalf("expected rotated session cookie, got %#v", rotatedCookies)
	}

	// Old cookie must no longer authenticate.
	recOld := httptest.NewRecorder()
	protected.ServeHTTP(recOld, req1)
	if recOld.Code != http.StatusFound || recOld.Header().Get("Location") != "/admin/login" {
		t.Fatalf("expected old pre-2FA cookie to be invalidated, got %d %q", recOld.Code, recOld.Header().Get("Location"))
	}

	// New rotated cookie succeeds.
	req2 := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	req2.AddCookie(rotatedCookies[0])
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with rotated 2FA session, got %d", rec2.Code)
	}

	// Legacy plaintext two_factor_secret rows must continue to work transparently on upgrade.
	if _, err := database.Exec(`UPDATE users SET two_factor_secret = ? WHERE id = ?`, secret, u.ID); err != nil {
		t.Fatalf("insert legacy plaintext secret: %v", err)
	}
	legacySecret, legacyEnabled, err := svc.GetTOTPSecret(u.ID)
	if err != nil || !legacyEnabled || legacySecret != secret {
		t.Fatalf("legacy plaintext TOTP secret failed: (%q, %v, %v)", legacySecret, legacyEnabled, err)
	}

	// Updating user password revokes active sessions.
	if err := svc.UpdateUser(u.ID, u.Name, u.DisplayName, u.Email, u.Slug, u.Role, "", "", "newpassword123"); err != nil {
		t.Fatalf("UpdateUser password: %v", err)
	}
	recAfterPwd := httptest.NewRecorder()
	protected.ServeHTTP(recAfterPwd, req2)
	if recAfterPwd.Code != http.StatusFound || recAfterPwd.Header().Get("Location") != "/admin/login" {
		t.Fatalf("expected session revoked after password change, got %d %q", recAfterPwd.Code, recAfterPwd.Header().Get("Location"))
	}

	// Disable 2FA
	if err := svc.DisableTOTP(u.ID); err != nil {
		t.Fatalf("DisableTOTP: %v", err)
	}
	_, enabled, _ := svc.GetTOTPSecret(u.ID)
	if enabled {
		t.Fatal("expected 2FA disabled")
	}
}

func TestAPIKeyCreateAuthAndRevoke(t *testing.T) {
	database, svc := setupAuthDB(t)
	u, err := svc.CreateUser("api@example.com", "API Admin", "password123", "admin", "apiadmin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	plain, key, err := svc.CreateAPIKey(u.ID, "CI Deploy", []string{"posts:read", "posts:create"}, "")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if !strings.HasPrefix(plain, "td_") || key.KeyPrefix != plain[:8] {
		t.Fatalf("unexpected key format: %q prefix=%q", plain, key.KeyPrefix)
	}
	if !key.Allows("posts:create") || key.Allows("posts:delete_any") {
		t.Fatalf("unexpected key permission scope: %#v", key.Permissions)
	}

	// Authenticate via Authorization header
	req := httptest.NewRequest(http.MethodGet, "/api/v1/posts", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	gotUser, gotKey, err := svc.AuthenticateBearerRequest(req)
	if err != nil || gotUser.ID != u.ID || gotKey.ID != key.ID {
		t.Fatalf("AuthenticateBearerRequest failed: %v user=%#v key=%#v", err, gotUser, gotKey)
	}
	if gotKey.LastUsedAt == "" {
		t.Fatal("expected last_used_at to be updated")
	}

	// Fail closed on corrupted permissions JSON
	if _, err := database.Exec(`UPDATE api_keys SET permissions = '{corrupt' WHERE id = ?`, key.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AuthenticateAPIKey(plain); err == nil {
		t.Fatal("expected corrupted permissions JSON to fail closed")
	}
	if _, err := database.Exec(`UPDATE api_keys SET permissions = '["posts:read"]' WHERE id = ?`, key.ID); err != nil {
		t.Fatal(err)
	}

	// Fail closed on unparseable expires_at
	if _, err := database.Exec(`UPDATE api_keys SET expires_at = 'not-a-timestamp' WHERE id = ?`, key.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AuthenticateAPIKey(plain); err == nil {
		t.Fatal("expected unparseable expires_at to fail closed")
	}
	if _, err := database.Exec(`UPDATE api_keys SET expires_at = NULL WHERE id = ?`, key.ID); err != nil {
		t.Fatal(err)
	}

	// Reject API key when owning user is locked
	if _, err := database.Exec(`UPDATE users SET locked_until = ? WHERE id = ?`, time.Now().UTC().Add(10*time.Minute).Format(time.RFC3339), u.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AuthenticateAPIKey(plain); err == nil {
		t.Fatal("expected locked user's API key to be rejected")
	}
	_ = svc.ClearLoginAttempts(u.ID)

	// List & Revoke
	keys, err := svc.ListAPIKeys(u.ID)
	if err != nil || len(keys) != 1 {
		t.Fatalf("ListAPIKeys failed: %v %#v", err, keys)
	}
	if err := svc.RevokeAPIKey(key.ID, u.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, _, err := svc.AuthenticateAPIKey(plain); err == nil {
		t.Fatal("expected revoked API key to fail authentication")
	}
}

func TestCSRFAndTwoFactorFailClosed(t *testing.T) {
	if TwoFactorVerified(context.Background()) {
		t.Fatal("expected TwoFactorVerified to fail closed when absent from context")
	}

	handler := CSRFMiddleware("csrf-test-secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Obtain a valid CSRF cookie via GET
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	cookies := getRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected CSRF cookie on GET")
	}
	csrfCookie := cookies[0]

	// 2. Mutating request with token ONLY in URL query string must be rejected
	qReq := httptest.NewRequest(http.MethodPost, "/admin/login?_csrf_token="+csrfCookie.Value, strings.NewReader("email=a@b.c"))
	qReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	qReq.AddCookie(csrfCookie)
	qRec := httptest.NewRecorder()
	handler.ServeHTTP(qRec, qReq)
	if qRec.Code != 419 {
		t.Fatalf("expected 419 when _csrf_token is only in URL query, got %d", qRec.Code)
	}

	// 3. Mutating request without prior CSRF cookie must be rejected without reading body
	bodyRead := false
	noCookieReq := httptest.NewRequest(http.MethodPost, "/admin/api/media/upload", &trackingReader{onRead: func() { bodyRead = true }})
	noCookieReq.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
	noCookieRec := httptest.NewRecorder()
	handler.ServeHTTP(noCookieRec, noCookieReq)
	if noCookieRec.Code != 419 {
		t.Fatalf("expected 419 without CSRF cookie, got %d", noCookieRec.Code)
	}
	if bodyRead {
		t.Fatal("expected CSRF middleware to reject missing cookie before reading request body")
	}

	// 4. Valid POST body form token succeeds (case-insensitive Content-Type)
	okReq := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader("_csrf_token="+csrfCookie.Value))
	okReq.Header.Set("Content-Type", "Application/X-WWW-Form-Urlencoded; charset=utf-8")
	okReq.AddCookie(csrfCookie)
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid POST CSRF token, got %d", okRec.Code)
	}
}

type trackingReader struct {
	onRead func()
}

func (tr *trackingReader) Read(p []byte) (int, error) {
	if tr.onRead != nil {
		tr.onRead()
	}
	return 0, http.ErrBodyReadAfterClose
}

func TestAPIKeyRequireScopesRejectsWildcardEvenWhenMixed(t *testing.T) {
	_, svc := setupAuthDB(t)
	u, err := svc.CreateUser("scope-test@example.com", "Scope Test", "StrongPass123!", "admin", "scope-test")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	for _, bad := range [][]string{nil, {}, {"*"}, {"posts:read", "*"}} {
		if _, _, err := svc.CreateAPIKeyWithOptions(APIKeyCreateOptions{
			UserID:         u.ID,
			Name:           "bad-key",
			Permissions:    bad,
			RequireScopes:  true,
			ValidateScopes: true,
		}); err == nil {
			t.Fatalf("expected error for RequireScopes with permissions=%v", bad)
		}
	}

	_, scopedKey, err := svc.CreateAPIKeyWithOptions(APIKeyCreateOptions{
		UserID:         u.ID,
		Name:           "good-key",
		Permissions:    []string{"posts:read", "pages:read"},
		RequireScopes:  true,
		ValidateScopes: true,
	})
	if err != nil {
		t.Fatalf("valid explicit scopes failed: %v", err)
	}
	if scopedKey.IsUnrestricted() {
		t.Fatalf("expected scopedKey.IsUnrestricted() == false")
	}

	_, legacyWildcard, err := svc.CreateAPIKey(u.ID, "legacy-wild", []string{"*"}, "")
	if err != nil {
		t.Fatalf("CreateAPIKey wildcard: %v", err)
	}
	if !legacyWildcard.IsUnrestricted() {
		t.Fatalf("expected legacy wildcard key IsUnrestricted() == true")
	}
}

package auth

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTOTPGenerationVerificationAnd2FASession(t *testing.T) {
	_, svc := setupAuthDB(t)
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

	// Reject enabling with wrong code
	if err := svc.EnableTOTP(u.ID, secret, "999999"); err == nil && code != "999999" {
		t.Fatal("expected EnableTOTP to fail with invalid code")
	}
	if err := svc.EnableTOTP(u.ID, secret, code); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	if !svc.VerifyUserTOTP(u.ID, code) {
		t.Fatal("expected VerifyUserTOTP to succeed")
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

	// Mark verified and retry
	if err := svc.MarkSession2FAVerified(req1); err != nil {
		t.Fatalf("MarkSession2FAVerified: %v", err)
	}
	rec2 := httptest.NewRecorder()
	protected.ServeHTTP(rec2, req1)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 after 2FA verified, got %d", rec2.Code)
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
	_, svc := setupAuthDB(t)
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

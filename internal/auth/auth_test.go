package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupAuthDB(t *testing.T) (*db.DB, *Service) {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return database, NewService(database, "test-secret-key")
}

func TestRBAC(t *testing.T) {
	admin := &User{ID: "u1", Role: "admin"}
	editor := &User{ID: "u2", Role: "editor"}
	author := &User{ID: "u3", Role: "author"}
	contrib := &User{ID: "u4", Role: "contributor"}

	if !Can(admin, "settings:manage") || Can(editor, "settings:manage") {
		t.Error("settings:manage should be admin-only")
	}
	if !Can(editor, "content:unfiltered_html") || Can(author, "content:unfiltered_html") {
		t.Error("content:unfiltered_html should be admin/editor only")
	}
	if !CanPublishContent(author, "post") || CanPublishContent(contrib, "post") {
		t.Error("posts:publish mismatch")
	}
	if CanPublishContent(author, "page") || !CanPublishContent(editor, "page") {
		t.Error("pages:publish mismatch")
	}
	if !CanEditContent(author, "post", "u3") || CanEditContent(author, "post", "u1") {
		t.Error("author ownership check failed")
	}
	if !CanEditContent(editor, "post", "u3") {
		t.Error("editor should edit any post")
	}
	if !HasRole(admin, "contributor") || HasRole(contrib, "editor") {
		t.Error("HasRole hierarchy failed")
	}
}

func TestAuthLoginLockoutAndSession(t *testing.T) {
	_, svc := setupAuthDB(t)

	u, err := svc.CreateUser("alice@example.com", "Alice", "supersecret123", "admin", "alice")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// 4 failed attempts -> ErrInvalidCredentials; 5th -> ErrAccountLocked
	for i := 1; i <= 4; i++ {
		if _, err := svc.Authenticate("alice@example.com", "wrong"); err != ErrInvalidCredentials {
			t.Fatalf("attempt %d: got %v, want ErrInvalidCredentials", i, err)
		}
	}
	if _, err := svc.Authenticate("alice@example.com", "wrong"); err != ErrAccountLocked {
		t.Fatalf("attempt 5: got %v, want ErrAccountLocked", err)
	}
	// Even with correct password, account stays locked
	if _, err := svc.Authenticate("alice@example.com", "supersecret123"); err != ErrAccountLocked {
		t.Fatalf("locked account: got %v, want ErrAccountLocked", err)
	}

	// Unlock manually and login cleanly
	_, _ = svc.db.Exec(`UPDATE users SET login_attempts = 0, locked_until = NULL WHERE id = ?`, u.ID)
	authed, err := svc.Authenticate("ALICE@example.com", "supersecret123")
	if err != nil || authed.ID != u.ID {
		t.Fatalf("valid login failed: %v", err)
	}

	// Session cookie roundtrip
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/login", nil)
	if _, err := svc.CreateSession(rec, req, authed.ID); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != SessionCookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	req2.AddCookie(cookies[0])
	resolved, _, err := svc.AuthenticateRequest(req2)
	if err != nil || resolved == nil || resolved.ID != u.ID {
		t.Fatalf("AuthenticateRequest failed: user=%v err=%v", resolved, err)
	}

	// Destroy session
	recOut := httptest.NewRecorder()
	svc.DestroySession(recOut, req2)
	resolvedAfter, _, _ := svc.AuthenticateRequest(req2)
	if resolvedAfter != nil {
		t.Fatal("expected nil user after DestroySession")
	}
}

func TestCSRFMiddleware(t *testing.T) {
	mw := CSRFMiddleware("csrf-test-secret")
	var issuedToken string
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuedToken = CSRFToken(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// 1. GET issues cookie + token
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	if rec1.Code != http.StatusOK || issuedToken == "" {
		t.Fatalf("GET failed: code=%d token=%q", rec1.Code, issuedToken)
	}
	csrfCookie := rec1.Result().Cookies()[0]

	// 2. POST without token -> 419
	reqBad := httptest.NewRequest(http.MethodPost, "/admin/login", nil)
	reqBad.AddCookie(csrfCookie)
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != 419 {
		t.Fatalf("POST without token: got %d, want 419", recBad.Code)
	}

	// 3. POST with form field _csrf_token -> 200
	form := url.Values{CSRFFormField: {issuedToken}}
	reqForm := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	reqForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqForm.AddCookie(csrfCookie)
	recForm := httptest.NewRecorder()
	h.ServeHTTP(recForm, reqForm)
	if recForm.Code != http.StatusOK {
		t.Fatalf("POST with form CSRF: got %d, want 200", recForm.Code)
	}

	// 4. POST with X-CSRF-Token header -> 200
	reqHdr := httptest.NewRequest(http.MethodPost, "/admin/api/test", nil)
	reqHdr.Header.Set(CSRFHeaderName, issuedToken)
	reqHdr.AddCookie(csrfCookie)
	recHdr := httptest.NewRecorder()
	h.ServeHTTP(recHdr, reqHdr)
	if recHdr.Code != http.StatusOK {
		t.Fatalf("POST with header CSRF: got %d, want 200", recHdr.Code)
	}
}

package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/media"
)

type recoveryTestEnv struct {
	cfg     *core.Config
	db      *db.DB
	auth    *auth.Service
	site    *content.SiteService
	mailSvc *mail.Service
	handler *Handler
	router  http.Handler
}

func setupRecoveryTestEnv(t *testing.T, basePath string) *recoveryTestEnv {
	t.Helper()
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = ":memory:"
	cfg.SessionSecret = "recovery-test-session-secret"
	cfg.AppKey = "recovery-test-app-key"
	cfg.AppBasePath = basePath
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{SiteName: "Recovery Test", SiteLanguage: "en"}); err != nil {
		t.Fatalf("SeedInitial: %v", err)
	}

	authSvc := auth.NewService(database, cfg.SessionSecret)
	authSvc.SetEncryptionKey(cfg.AppKey)
	siteSvc := content.NewSiteService(database)
	mailSvc := mail.NewService(siteSvc, cfg.AppKey)

	h, err := NewHandler(Handler{
		Config: cfg,
		DB:     database,
		Auth:   authSvc,
		Site:   siteSvc,
		Posts:  content.NewPostService(database),
		Media:  media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes),
		Mail:   mailSvc,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	router := core.BasePathMiddleware(basePath)(mux)

	return &recoveryTestEnv{
		cfg:     cfg,
		db:      database,
		auth:    authSvc,
		site:    siteSvc,
		mailSvc: mailSvc,
		handler: h,
		router:  router,
	}
}

func (e *recoveryTestEnv) send(req *http.Request, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func extractCSRF(cookies []*http.Cookie) string {
	for _, c := range cookies {
		if c.Name == auth.CSRFCookieName {
			return c.Value
		}
	}
	return ""
}

func TestAdminEmailPasswordResetFlow(t *testing.T) {
	env := setupRecoveryTestEnv(t, "/blog")
	env.cfg.AppURL = "https://cms.example.test"

	u, err := env.auth.CreateUser("admin@example.test", "Admin", "oldpassword123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Enable 2FA and lock the account.
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	code, err := auth.TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	if err := env.auth.EnableTOTP(u.ID, secret, code); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	for i := 0; i < auth.MaxLoginAttempts; i++ {
		if _, _, err := env.auth.RecordFailed2FAAttempt(u.ID); err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}

	// 1. With mail disabled, login hides forgot-password link and /admin/forgot-password redirects.
	res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/login", nil))
	if res.Code != http.StatusOK || strings.Contains(res.Body.String(), "/admin/forgot-password") {
		t.Fatalf("expected login without forgot link when mail is disabled, status=%d", res.Code)
	}
	res = env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/forgot-password", nil))
	if res.Code != http.StatusFound || res.Header().Get("Location") != "/blog/admin/login" {
		t.Fatalf("expected redirect to login when mail disabled, status=%d loc=%q", res.Code, res.Header().Get("Location"))
	}

	// 2. Configure mail transport and capture outbound messages.
	if err := env.mailSvc.SaveSettings(mail.Settings{
		Driver:    mail.DriverSMTP,
		FromEmail: "noreply@example.test",
		SMTPHost:  "smtp.example.test",
	}, "", false); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	var sent []mail.Message
	env.mailSvc.SendFuncContext = func(_ context.Context, _ mail.Settings, msg mail.Message) error {
		sent = append(sent, msg)
		return nil
	}

	res = env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/login", nil))
	if !strings.Contains(res.Body.String(), `/blog/admin/forgot-password`) {
		t.Fatalf("expected forgot-password link on login page")
	}

	// 3. Unknown email still returns generic confirmation without sending email.
	getForgot := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/forgot-password", nil))
	csrfCookies := getForgot.Result().Cookies()
	csrf := extractCSRF(csrfCookies)

	form := url.Values{"_csrf_token": {csrf}, "email": {"nobody@example.test"}}
	req := httptest.NewRequest(http.MethodPost, "/blog/admin/forgot-password", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res = env.send(req, csrfCookies...)
	if res.Code != http.StatusOK || len(sent) != 0 {
		t.Fatalf("unknown email status=%d sent=%d", res.Code, len(sent))
	}

	// 4. Known email sends reset link under /blog.
	form = url.Values{"_csrf_token": {csrf}, "email": {"admin@example.test"}}
	req = httptest.NewRequest(http.MethodPost, "/blog/admin/forgot-password", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res = env.send(req, csrfCookies...)
	if res.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("known email status=%d sent=%d", res.Code, len(sent))
	}

	re := regexp.MustCompile(`https://cms\.example\.test/blog/admin/reset-password\?token=([a-f0-9]+)`)
	matches := re.FindStringSubmatch(sent[0].Body)
	if len(matches) != 2 {
		t.Fatalf("reset URL missing or malformed in email body:\n%s", sent[0].Body)
	}
	rawToken := matches[1]

	// 5. GET reset form sets Referrer-Policy: no-referrer and Cache-Control: private, no-store.
	getReset := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/reset-password?token="+rawToken, nil))
	if getReset.Code != http.StatusOK {
		t.Fatalf("GET reset-password status=%d", getReset.Code)
	}
	if got := getReset.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := getReset.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	resetCookies := getReset.Result().Cookies()
	resetCSRF := extractCSRF(resetCookies)

	// 6. Mismatched confirmation returns 400 without consuming token.
	form = url.Values{
		"_csrf_token":      {resetCSRF},
		"token":            {rawToken},
		"password":         {"newpassword789"},
		"password_confirm": {"different789"},
	}
	req = httptest.NewRequest(http.MethodPost, "/blog/admin/reset-password", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res = env.send(req, resetCookies...)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("mismatch password status = %d, want 400", res.Code)
	}

	// 7. Matching confirmation updates password, clears lockout, preserves 2FA, and invalidates token.
	form.Set("password_confirm", "newpassword789")
	req = httptest.NewRequest(http.MethodPost, "/blog/admin/reset-password", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res = env.send(req, resetCookies...)
	if res.Code != http.StatusFound || res.Header().Get("Location") != "/blog/admin/login" {
		t.Fatalf("POST reset-password status=%d loc=%q", res.Code, res.Header().Get("Location"))
	}

	authed, err := env.auth.Authenticate("admin@example.test", "newpassword789")
	if err != nil {
		t.Fatalf("Authenticate after email reset failed: %v", err)
	}
	if !authed.TwoFactorEnabled {
		t.Fatal("email password reset must keep 2FA enabled")
	}

	// Token replay is rejected.
	replay := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/reset-password?token="+rawToken, nil))
	if replay.Code != http.StatusBadRequest {
		t.Fatalf("replayed reset link status=%d, want 400", replay.Code)
	}
}

func TestAdminFileRecoveryFlow(t *testing.T) {
	env := setupRecoveryTestEnv(t, "/blog")
	u, err := env.auth.CreateUser("owner@example.test", "Owner", "originalpass123", "admin", "owner")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Enable 2FA and lock the account.
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	code, err := auth.TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	if err := env.auth.EnableTOTP(u.ID, secret, code); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	for i := 0; i < auth.MaxLoginAttempts; i++ {
		if _, _, err := env.auth.RecordFailed2FAAttempt(u.ID); err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}

	recFile := filepath.Join(env.cfg.DataDir, ".recovery")

	// 1. Missing file -> 404.
	if res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil)); res.Code != http.StatusNotFound {
		t.Fatalf("missing .recovery status=%d, want 404", res.Code)
	}

	// 2. Short code (< 24 chars) -> 404.
	if err := os.WriteFile(recFile, []byte("too-short-code\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil)); res.Code != http.StatusNotFound {
		t.Fatalf("short .recovery status=%d, want 404", res.Code)
	}

	// 3. Expired file (> 30 min old) -> 404.
	validCode := "recovery-secret-code-1234567890-abcdef"
	if err := os.WriteFile(recFile, []byte(validCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-35 * time.Minute)
	if err := os.Chtimes(recFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil)); res.Code != http.StatusNotFound {
		t.Fatalf("expired .recovery status=%d, want 404", res.Code)
	}

	// 4. Symlink -> 404.
	if err := os.Remove(recFile); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(t.TempDir(), "real-secret")
	if err := os.WriteFile(targetFile, []byte(validCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, recFile); err != nil {
		t.Fatal(err)
	}
	if res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil)); res.Code != http.StatusNotFound {
		t.Fatalf("symlink .recovery status=%d, want 404", res.Code)
	}
	if err := os.Remove(recFile); err != nil {
		t.Fatal(err)
	}

	// 5. 5 invalid attempts delete the .recovery file automatically.
	if err := os.WriteFile(recFile, []byte(validCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getRec := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET active .recovery status=%d, want 200", getRec.Code)
	}
	cookies := getRec.Result().Cookies()
	csrf := extractCSRF(cookies)

	for attempt := 1; attempt <= recoveryMaxAttempts; attempt++ {
		form := url.Values{"_csrf_token": {csrf}, "code": {"wrong-code-attempt-value-123456789"}}
		req := httptest.NewRequest(http.MethodPost, "/blog/admin/recovery", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := env.send(req, cookies...)
		if attempt < recoveryMaxAttempts && res.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status=%d, want 401", attempt, res.Code)
		}
		if attempt == recoveryMaxAttempts && res.Code != http.StatusForbidden {
			t.Fatalf("final attempt status=%d, want 403", res.Code)
		}
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Fatalf("expected .recovery file to be deleted after %d failed attempts, err=%v", recoveryMaxAttempts, err)
	}

	// 6. Fresh .recovery file -> verify -> apply password + unlock + disable 2FA -> auto-deleted.
	validCode2 := "fresh-recovery-secret-code-9876543210-xyz"
	if err := os.WriteFile(recFile, []byte(validCode2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"_csrf_token": {csrf}, "code": {validCode2}}
	req := httptest.NewRequest(http.MethodPost, "/blog/admin/recovery", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	verifyRes := env.send(req, cookies...)
	if verifyRes.Code != http.StatusOK || !strings.Contains(verifyRes.Body.String(), "owner@example.test") {
		t.Fatalf("verify recovery status=%d body missing user", verifyRes.Code)
	}
	grantRe := regexp.MustCompile(`name="recovery_grant"\s+value="([^"]+)"`)
	grantMatches := grantRe.FindStringSubmatch(verifyRes.Body.String())
	if len(grantMatches) != 2 {
		t.Fatalf("missing recovery_grant in verify response")
	}

	applyForm := url.Values{
		"_csrf_token":      {csrf},
		"recovery_grant":   {grantMatches[1]},
		"user_id":          {u.ID},
		"password":         {"recoveredpass999"},
		"password_confirm": {"recoveredpass999"},
		"unlock":           {"1"},
		"disable_2fa":      {"1"},
	}
	req = httptest.NewRequest(http.MethodPost, "/blog/admin/recovery/apply", strings.NewReader(applyForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	applyRes := env.send(req, cookies...)
	if applyRes.Code != http.StatusFound || applyRes.Header().Get("Location") != "/blog/admin/login" {
		t.Fatalf("apply recovery status=%d loc=%q body=%s", applyRes.Code, applyRes.Header().Get("Location"), applyRes.Body.String())
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Fatalf("expected .recovery file to be deleted after apply, err=%v", err)
	}

	// Owner can now sign in with new password, unlocked, and 2FA disabled.
	authed, err := env.auth.Authenticate("owner@example.test", "recoveredpass999")
	if err != nil {
		t.Fatalf("Authenticate after file recovery failed: %v", err)
	}
	if authed.TwoFactorEnabled {
		t.Fatal("expected 2FA disabled after file recovery")
	}
	// Endpoint returns 404 again now that .recovery was removed.
	if res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil)); res.Code != http.StatusNotFound {
		t.Fatalf("post-recovery GET status=%d, want 404", res.Code)
	}
}

func TestAdminUnlockOtherUser(t *testing.T) {
	env := setupRecoveryTestEnv(t, "")
	adminUser, err := env.auth.CreateUser("admin@example.test", "Admin", "adminpass123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	editorUser, err := env.auth.CreateUser("editor@example.test", "Editor", "editorpass123", "editor", "editor")
	if err != nil {
		t.Fatalf("CreateUser editor: %v", err)
	}
	for i := 0; i < auth.MaxLoginAttempts; i++ {
		if _, _, err := env.auth.RecordFailed2FAAttempt(editorUser.ID); err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}

	makeSession := func(userID string) []*http.Cookie {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
		if _, err := env.auth.CreateSession(rec, req, userID); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return rec.Result().Cookies()
	}

	// Non-admin (editor) cannot unlock users.
	editorCookies := makeSession(editorUser.ID)
	dashRes := env.send(httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil), editorCookies...)
	editorCookies = append(editorCookies, dashRes.Result().Cookies()...)
	editorCSRF := extractCSRF(editorCookies)

	req := httptest.NewRequest(http.MethodPost, "/admin/users/"+editorUser.ID+"/unlock", strings.NewReader(url.Values{"_csrf_token": {editorCSRF}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res := env.send(req, editorCookies...); res.Code != http.StatusForbidden {
		t.Fatalf("editor unlock status=%d, want 403", res.Code)
	}

	// Admin sees locked badge + unlock button on /admin/users and /admin/users/{id}/edit.
	adminCookies := makeSession(adminUser.ID)
	usersRes := env.send(httptest.NewRequest(http.MethodGet, "/admin/users", nil), adminCookies...)
	if usersRes.Code != http.StatusOK || !strings.Contains(usersRes.Body.String(), `/admin/users/`+editorUser.ID+`/unlock`) {
		t.Fatalf("expected unlock form on /admin/users, status=%d", usersRes.Code)
	}
	adminCookies = append(adminCookies, usersRes.Result().Cookies()...)
	adminCSRF := extractCSRF(adminCookies)

	editRes := env.send(httptest.NewRequest(http.MethodGet, "/admin/users/"+editorUser.ID+"/edit", nil), adminCookies...)
	if editRes.Code != http.StatusOK || !strings.Contains(editRes.Body.String(), `/admin/users/`+editorUser.ID+`/unlock`) {
		t.Fatalf("expected unlock banner on user edit page, status=%d", editRes.Code)
	}

	// Admin unlocks editor.
	form := url.Values{"_csrf_token": {adminCSRF}}
	req = httptest.NewRequest(http.MethodPost, "/admin/users/"+editorUser.ID+"/unlock", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	unlockRes := env.send(req, adminCookies...)
	if unlockRes.Code != http.StatusFound || unlockRes.Header().Get("Location") != "/admin/users" {
		t.Fatalf("admin unlock status=%d loc=%q", unlockRes.Code, unlockRes.Header().Get("Location"))
	}

	// Editor can now log in again.
	if _, err := env.auth.Authenticate("editor@example.test", "editorpass123"); err != nil {
		t.Fatalf("editor Authenticate after admin unlock failed: %v", err)
	}
}

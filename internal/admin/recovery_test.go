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

	// 2. Configure mail transport, but verify missing/invalid APP_URL still disables email reset.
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

	env.cfg.AppURL = ""
	res = env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/login", nil))
	if strings.Contains(res.Body.String(), "/admin/forgot-password") {
		t.Fatalf("forgot-password link must stay hidden when APP_URL is empty")
	}
	env.cfg.AppURL = "javascript:alert(1)"
	res = env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/forgot-password", nil))
	if res.Code != http.StatusFound || res.Header().Get("Location") != "/blog/admin/login" {
		t.Fatalf("invalid APP_URL should disable forgot-password, status=%d", res.Code)
	}

	// Restore valid canonical APP_URL and verify Host header spoofing is ignored.
	env.cfg.AppURL = "https://cms.example.test"
	if err := env.auth.SetAdminLocale(context.Background(), u.ID, "ja"); err != nil {
		t.Fatalf("SetAdminLocale: %v", err)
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

	// 4. Known email sends reset link using canonical APP_URL (ignoring spoofed Host) in recipient's locale.
	form = url.Values{"_csrf_token": {csrf}, "email": {"admin@example.test"}}
	req = httptest.NewRequest(http.MethodPost, "/blog/admin/forgot-password", strings.NewReader(form.Encode()))
	req.Host = "evil.attacker.invalid"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res = env.send(req, csrfCookies...)
	if res.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("known email status=%d sent=%d", res.Code, len(sent))
	}
	if !strings.Contains(sent[0].Subject, "パスワード再設定") {
		t.Fatalf("expected Japanese reset email subject for ja recipient, got %q", sent[0].Subject)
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

	// 4. Symlink -> 404 (skip symlink creation on platforms without symlink privileges).
	if err := os.Remove(recFile); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(t.TempDir(), "real-secret")
	if err := os.WriteFile(targetFile, []byte(validCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, recFile); err == nil {
		if res := env.send(httptest.NewRequest(http.MethodGet, "/blog/admin/recovery", nil)); res.Code != http.StatusNotFound {
			t.Fatalf("symlink .recovery status=%d, want 404", res.Code)
		}
		if err := os.Remove(recFile); err != nil {
			t.Fatal(err)
		}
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

func TestAdminFileRecoveryValidationPreservesFileAndCheckboxesAndUnlockRevokesSessions(t *testing.T) {
	env := setupRecoveryTestEnv(t, "")
	u, err := env.auth.CreateUser("owner@example.test", "Owner", "originalpass123", "admin", "owner")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Create an active session and lock the account.
	sessRec := httptest.NewRecorder()
	sessReq := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	if _, err := env.auth.CreateSession(sessRec, sessReq, u.ID); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	activeSessionCookie := sessRec.Result().Cookies()[0]
	for i := 0; i < auth.MaxLoginAttempts; i++ {
		if _, _, err := env.auth.RecordFailed2FAAttempt(u.ID); err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}

	recFile := filepath.Join(env.cfg.DataDir, ".recovery")
	validCode := "recovery-validation-secret-code-123456789"
	if err := os.WriteFile(recFile, []byte(validCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getRec := env.send(httptest.NewRequest(http.MethodGet, "/admin/recovery", nil))
	cookies := getRec.Result().Cookies()
	csrf := extractCSRF(cookies)

	verifyForm := url.Values{"_csrf_token": {csrf}, "code": {validCode}}
	req := httptest.NewRequest(http.MethodPost, "/admin/recovery", strings.NewReader(verifyForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	verifyRes := env.send(req, cookies...)
	grantRe := regexp.MustCompile(`name="recovery_grant"\s+value="([^"]+)"`)
	grantMatches := grantRe.FindStringSubmatch(verifyRes.Body.String())
	if len(grantMatches) != 2 {
		t.Fatalf("missing recovery_grant in verify response")
	}
	grant := grantMatches[1]

	// 1. Over-72-byte Japanese password with unlock UNCHECKED and disable_2fa CHECKED:
	//    must fail with 400, preserve .recovery file, and preserve both checkbox states.
	longJP := "あいうえおかきくけこさしすせそたちつてとなにぬねの"
	badForm := url.Values{
		"_csrf_token":      {csrf},
		"recovery_grant":   {grant},
		"user_id":          {u.ID},
		"password":         {longJP},
		"password_confirm": {longJP},
		"disable_2fa":      {"1"},
	}
	req = httptest.NewRequest(http.MethodPost, "/admin/recovery/apply", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRes := env.send(req, cookies...)
	if badRes.Code != http.StatusBadRequest {
		t.Fatalf("over-72-byte password status=%d, want 400", badRes.Code)
	}
	if _, err := os.Stat(recFile); err != nil {
		t.Fatalf(".recovery file must be preserved on password validation error, stat err=%v", err)
	}
	body := badRes.Body.String()
	if strings.Contains(body, `name="unlock" value="1" checked`) {
		t.Fatalf("expected unlock checkbox to remain unchecked after validation error")
	}
	if !strings.Contains(body, `name="disable_2fa" value="1" checked`) {
		t.Fatalf("expected disable_2fa checkbox to remain checked after validation error")
	}

	// 2. Unlock-only recovery must also revoke existing sessions consistently.
	unlockOnlyForm := url.Values{
		"_csrf_token":    {csrf},
		"recovery_grant": {grant},
		"user_id":        {u.ID},
		"unlock":         {"1"},
	}
	req = httptest.NewRequest(http.MethodPost, "/admin/recovery/apply", strings.NewReader(unlockOnlyForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	applyRes := env.send(req, cookies...)
	if applyRes.Code != http.StatusFound || applyRes.Header().Get("Location") != "/admin/login" {
		t.Fatalf("unlock-only recovery status=%d loc=%q", applyRes.Code, applyRes.Header().Get("Location"))
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Fatalf("expected .recovery deleted after unlock-only apply, err=%v", err)
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	checkReq.AddCookie(activeSessionCookie)
	if su, _, err := env.auth.AuthenticateRequest(checkReq); err != nil || su != nil {
		t.Fatalf("unlock-only file recovery must revoke existing sessions, user=%v err=%v", su, err)
	}
}

func TestBuildResetPasswordURLCanonicalOrigins(t *testing.T) {
	cases := []struct {
		name     string
		appURL   string
		basePath string
		wantURL  string
		wantOK   bool
	}{
		{"root", "https://example.com", "", "https://example.com/admin/reset-password?token=abc", true},
		{"subdir via basePath", "https://example.com", "/blog", "https://example.com/blog/admin/reset-password?token=abc", true},
		{"subdir in APP_URL and basePath (no duplicate)", "https://example.com/blog", "/blog", "https://example.com/blog/admin/reset-password?token=abc", true},
		{"subdir in APP_URL only (stripped proxy)", "https://example.com/blog", "", "https://example.com/blog/admin/reset-password?token=abc", true},
		{"empty APP_URL rejected", "", "", "", false},
		{"invalid scheme rejected", "ftp://example.com", "", "", false},
		{"userinfo rejected", "https://user:pass@example.com", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{Config: &core.Config{AppURL: tc.appURL}}
			req := httptest.NewRequest(http.MethodPost, "/admin/forgot-password", nil)
			req.Host = "spoofed.invalid"
			req = req.WithContext(core.WithBasePath(req.Context(), tc.basePath))
			got, ok := h.buildResetPasswordURL(req, "abc")
			if ok != tc.wantOK || got != tc.wantURL {
				t.Fatalf("buildResetPasswordURL() = (%q, %v), want (%q, %v)", got, ok, tc.wantURL, tc.wantOK)
			}
		})
	}
}

func TestDBBackedResetEmailThrottleAcrossHandlers(t *testing.T) {
	env := setupRecoveryTestEnv(t, "")
	env.cfg.AppURL = "https://cms.example.test"
	if _, err := env.auth.CreateUser("cgi@example.test", "CGI", "initialpass123", "admin", "cgi"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := env.mailSvc.SaveSettings(mail.Settings{
		Driver:    mail.DriverSMTP,
		FromEmail: "noreply@example.test",
		SMTPHost:  "smtp.example.test",
	}, "", false); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sentCount := 0
	env.mailSvc.SendFuncContext = func(_ context.Context, _ mail.Settings, _ mail.Message) error {
		sentCount++
		return nil
	}

	// Simulate fresh CGI processes (new Handler + fresh in-memory limiters per request).
	for i := 0; i < emailResetMaxPerWindow+2; i++ {
		h, err := NewHandler(Handler{
			Config: env.cfg,
			DB:     env.db,
			Auth:   env.auth,
			Site:   env.site,
			Posts:  content.NewPostService(env.db),
			Mail:   env.mailSvc,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		mux := http.NewServeMux()
		h.Register(mux)
		getRes := httptest.NewRecorder()
		mux.ServeHTTP(getRes, httptest.NewRequest(http.MethodGet, "/admin/forgot-password", nil))
		cookies := getRes.Result().Cookies()
		csrf := extractCSRF(cookies)

		form := url.Values{"_csrf_token": {csrf}, "email": {"cgi@example.test"}}
		req := httptest.NewRequest(http.MethodPost, "/admin/forgot-password", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		postRes := httptest.NewRecorder()
		mux.ServeHTTP(postRes, req)
		if postRes.Code != http.StatusOK {
			t.Fatalf("CGI request %d status=%d", i, postRes.Code)
		}
	}
	if sentCount != emailResetMaxPerWindow {
		t.Fatalf("DB-backed reset email throttle sent %d emails across fresh handlers, want %d", sentCount, emailResetMaxPerWindow)
	}
}

func TestEmailResetCleanupFailureReportsSavedState(t *testing.T) {
	env := setupRecoveryTestEnv(t, "")
	env.cfg.AppURL = "https://cms.example.test"
	u, err := env.auth.CreateUser("partial@example.test", "Partial", "initialpass123", "admin", "partial")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawToken, _, err := env.auth.CreatePasswordResetToken(u.Email, auth.PasswordResetTokenTTL)
	if err != nil {
		t.Fatalf("CreatePasswordResetToken: %v", err)
	}

	getReset := env.send(httptest.NewRequest(http.MethodGet, "/admin/reset-password?token="+rawToken, nil))
	cookies := getReset.Result().Cookies()
	csrf := extractCSRF(cookies)

	// Force post-update session revocation failure after password update commits.
	if _, err := env.db.Exec(`DROP TABLE sessions`); err != nil {
		t.Fatalf("drop sessions: %v", err)
	}

	form := url.Values{
		"_csrf_token":      {csrf},
		"token":            {rawToken},
		"password":         {"savednewpass789"},
		"password_confirm": {"savednewpass789"},
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/reset-password", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res := env.send(req, cookies...)
	if res.Code != http.StatusFound || res.Header().Get("Location") != "/admin/login" {
		t.Fatalf("expected redirect to login with partial-cleanup warning, got status=%d loc=%q", res.Code, res.Header().Get("Location"))
	}
	if _, err := env.auth.Authenticate(u.Email, "savednewpass789"); err != nil {
		t.Fatalf("new password should be saved despite cleanup error: %v", err)
	}
}

func TestRecordFailedRecoveryAttemptFailurePropagation(t *testing.T) {
	// Make .recovery.attempts a directory so writing the attempt counter fails cleanly.
	dataDir := t.TempDir()
	recFile := filepath.Join(dataDir, recoveryFileName)
	if err := os.WriteFile(recFile, []byte("valid-recovery-code-1234567890-abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(recFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dataDir, recoveryAttemptsFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	exhausted, deleted, err := recordFailedRecoveryAttempt(dataDir, recFile, fi.ModTime())
	if err == nil || exhausted || deleted {
		t.Fatalf("expected attempt-persistence error, got exhausted=%v deleted=%v err=%v", exhausted, deleted, err)
	}
}

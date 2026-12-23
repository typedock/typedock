package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func setupCLIAuth(t *testing.T) (*auth.Service, *auth.User) {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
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
	authSvc := auth.NewService(database, "cli-test-secret")
	authSvc.SetEncryptionKey("cli-test-app-key")
	u, err := authSvc.CreateUser("admin@example.com", "Admin", "initialpass123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return authSvc, u
}

func TestRunUserListUnlockResetPasswordAndDisable2FA(t *testing.T) {
	authSvc, u := setupCLIAuth(t)
	if _, err := authSvc.CreateServiceAccount("deploy-bot"); err != nil {
		t.Fatalf("CreateServiceAccount: %v", err)
	}

	// Lock user and enable 2FA.
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	code, err := auth.TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	if err := authSvc.EnableTOTP(u.ID, secret, code); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	for i := 0; i < auth.MaxLoginAttempts; i++ {
		if _, _, err := authSvc.RecordFailed2FAAttempt(u.ID); err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}

	// 1. list (human only by default, -all includes service account)
	var out, errBuf bytes.Buffer
	if err := RunUser([]string{"list", "-json"}, authSvc, nil, &out, &errBuf); err != nil {
		t.Fatalf("user list: %v", err)
	}
	var listResp struct {
		Users []userListItem `json:"users"`
	}
	if err := json.Unmarshal(out.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listResp.Users) != 1 || !listResp.Users[0].Locked || !listResp.Users[0].TwoFactorEnabled {
		t.Fatalf("unexpected user list: %+v", listResp.Users)
	}

	out.Reset()
	if err := RunUser([]string{"list", "-all", "-json"}, authSvc, nil, &out, &errBuf); err != nil {
		t.Fatalf("user list -all: %v", err)
	}
	if err := json.Unmarshal(out.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list -all: %v", err)
	}
	if len(listResp.Users) != 2 {
		t.Fatalf("expected 2 users with -all, got %d", len(listResp.Users))
	}

	// 2. unlock
	out.Reset()
	if err := RunUser([]string{"unlock", "-email", u.Email, "-json"}, authSvc, nil, &out, &errBuf); err != nil {
		t.Fatalf("user unlock: %v", err)
	}
	unlocked, err := authSvc.GetUserByID(u.ID)
	if err != nil || auth.IsUserLocked(unlocked) {
		t.Fatalf("expected unlocked user, err=%v", err)
	}

	// 3. reset-password via -password-stdin (also revokes active session)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/login", nil)
	if _, err := authSvc.CreateSession(rec, req, u.ID); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessCookie := rec.Result().Cookies()[0]

	out.Reset()
	if err := RunUser([]string{"reset-password", "-email", u.Email, "-password-stdin"}, authSvc, strings.NewReader("stdinpassword999\n"), &out, &errBuf); err != nil {
		t.Fatalf("user reset-password -password-stdin: %v", err)
	}
	if _, err := authSvc.Authenticate(u.Email, "stdinpassword999"); err != nil {
		t.Fatalf("Authenticate after stdin reset failed: %v", err)
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	checkReq.AddCookie(sessCookie)
	if su, _, err := authSvc.AuthenticateRequest(checkReq); err != nil || su != nil {
		t.Fatalf("expected session revoked after reset-password, user=%v err=%v", su, err)
	}

	// 4. reset-password via -generate
	out.Reset()
	if err := RunUser([]string{"reset-password", "-email", u.Email, "-generate", "-json"}, authSvc, nil, &out, &errBuf); err != nil {
		t.Fatalf("user reset-password -generate: %v", err)
	}
	var genResp struct {
		GeneratedPassword string `json:"generated_password"`
	}
	if err := json.Unmarshal(out.Bytes(), &genResp); err != nil || len(genResp.GeneratedPassword) < 16 {
		t.Fatalf("unexpected generate output: %q err=%v", out.String(), err)
	}
	if _, err := authSvc.Authenticate(u.Email, genResp.GeneratedPassword); err != nil {
		t.Fatalf("Authenticate with generated password failed: %v", err)
	}

	// 5. disable-2fa
	out.Reset()
	if err := RunUser([]string{"disable-2fa", "-email", u.Email}, authSvc, nil, &out, &errBuf); err != nil {
		t.Fatalf("user disable-2fa: %v", err)
	}
	after2FA, err := authSvc.GetUserByID(u.ID)
	if err != nil || after2FA.TwoFactorEnabled {
		t.Fatalf("expected 2FA disabled, user=%+v err=%v", after2FA, err)
	}
}

func TestRunUserResetPasswordRejectsOver72BytesAndPrintsGeneratedOnCleanupError(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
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
	authSvc := auth.NewService(database, "cli-test-secret")
	u, err := authSvc.CreateUser("admin@example.com", "Admin", "initialpass123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Reject >72-byte password cleanly before updating DB.
	var out, errBuf bytes.Buffer
	longJP := "あいうえおかきくけこさしすせそたちつてとなにぬねの"
	if err := RunUser([]string{"reset-password", "-email", u.Email, "-password-stdin"}, authSvc, strings.NewReader(longJP+"\n"), &out, &errBuf); err == nil {
		t.Fatal("expected error for >72-byte password")
	}

	// Simulate session-revocation failure during -generate: generated password must still be printed.
	if _, err := database.Exec(`DROP TABLE sessions`); err != nil {
		t.Fatalf("drop sessions: %v", err)
	}
	out.Reset()
	err = RunUser([]string{"reset-password", "-email", u.Email, "-generate", "-json"}, authSvc, nil, &out, &errBuf)
	if err == nil {
		t.Fatal("expected CleanupError when sessions table is missing")
	}
	var payload struct {
		PasswordUpdated   bool   `json:"password_updated"`
		GeneratedPassword string `json:"generated_password"`
		CleanupError      string `json:"cleanup_error"`
	}
	if jsonErr := json.Unmarshal(out.Bytes(), &payload); jsonErr != nil {
		t.Fatalf("expected JSON payload with generated password despite cleanup error, got %q (%v)", out.String(), jsonErr)
	}
	if !payload.PasswordUpdated || len(payload.GeneratedPassword) < 16 || payload.CleanupError == "" {
		t.Fatalf("unexpected partial-cleanup JSON payload: %+v", payload)
	}
	if _, authErr := authSvc.Authenticate(u.Email, payload.GeneratedPassword); authErr != nil {
		t.Fatalf("Authenticate with printed generated password failed: %v", authErr)
	}
}

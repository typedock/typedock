package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/core"
)

func TestPasswordResetTokenLifecycle(t *testing.T) {
	database, svc := setupAuthDB(t)

	u, err := svc.CreateUser("admin@example.com", "Admin", "oldpassword123", "admin", "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Enable 2FA so we can prove email password reset does not disable 2FA.
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	code, err := TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	if err := svc.EnableTOTP(u.ID, secret, code); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}

	// Create an active session and lock the account.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/login", nil)
	if _, err := svc.CreateSession(rec, req, u.ID); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessionCookie := rec.Result().Cookies()[0]

	for i := 0; i < MaxLoginAttempts; i++ {
		_, _, err := svc.RecordFailed2FAAttempt(u.ID)
		if err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}
	lockedUser, err := svc.GetUserByID(u.ID)
	if err != nil || !IsUserLocked(lockedUser) {
		t.Fatalf("expected user to be locked, err=%v", err)
	}

	// Issue two reset tokens; consuming one must invalidate both.
	tok1, owner, err := svc.CreatePasswordResetToken("ADMIN@example.com", PasswordResetTokenTTL)
	if err != nil || owner.ID != u.ID || tok1 == "" {
		t.Fatalf("CreatePasswordResetToken 1 failed: tok=%q owner=%v err=%v", tok1, owner, err)
	}
	tok2, _, err := svc.CreatePasswordResetToken("admin@example.com", PasswordResetTokenTTL)
	if err != nil || tok2 == "" {
		t.Fatalf("CreatePasswordResetToken 2 failed: err=%v", err)
	}

	verified, err := svc.VerifyPasswordResetToken(tok1)
	if err != nil || verified.ID != u.ID {
		t.Fatalf("VerifyPasswordResetToken failed: user=%v err=%v", verified, err)
	}

	// Reject short password without consuming token.
	if _, err := svc.ConsumePasswordResetToken(tok1, "short"); err == nil {
		t.Fatal("expected error for short password")
	}
	if _, err := svc.VerifyPasswordResetToken(tok1); err != nil {
		t.Fatalf("token should still be valid after rejected short password: %v", err)
	}

	// Consume tok1 with a valid password.
	updated, err := svc.ConsumePasswordResetToken(tok1, "newpassword456")
	if err != nil {
		t.Fatalf("ConsumePasswordResetToken: %v", err)
	}
	if updated.ID != u.ID || IsUserLocked(updated) {
		t.Fatalf("expected unlocked updated user, got locked=%v", IsUserLocked(updated))
	}

	// Token cannot be reused, and sibling token tok2 is also invalidated.
	if _, err := svc.ConsumePasswordResetToken(tok1, "anotherpass789"); !errors.Is(err, ErrInvalidResetToken) {
		t.Fatalf("reused token err = %v, want ErrInvalidResetToken", err)
	}
	if _, err := svc.VerifyPasswordResetToken(tok2); !errors.Is(err, ErrInvalidResetToken) {
		t.Fatalf("sibling token err = %v, want ErrInvalidResetToken", err)
	}

	// Active session was revoked.
	checkReq := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	checkReq.AddCookie(sessionCookie)
	if sessUser, _, err := svc.AuthenticateRequest(checkReq); err != nil || sessUser != nil {
		t.Fatalf("expected revoked session after password reset, user=%v err=%v", sessUser, err)
	}

	// New password works, lockout cleared, and 2FA remains enabled.
	authed, err := svc.Authenticate("admin@example.com", "newpassword456")
	if err != nil {
		t.Fatalf("Authenticate with new password failed: %v", err)
	}
	if !authed.TwoFactorEnabled {
		t.Fatal("email password reset must preserve 2FA enrollment")
	}

	// Expired token is rejected and pruned.
	expiredTok, _, err := svc.CreatePasswordResetToken("admin@example.com", time.Minute)
	if err != nil {
		t.Fatalf("CreatePasswordResetToken expired: %v", err)
	}
	past := core.FormatTime(time.Now().UTC().Add(-2 * time.Minute))
	if _, err := database.Exec(`UPDATE password_resets SET expires_at = ? WHERE token_hash = ?`, past, hashToken(expiredTok)); err != nil {
		t.Fatalf("force expire token: %v", err)
	}
	if _, err := svc.VerifyPasswordResetToken(expiredTok); !errors.Is(err, ErrInvalidResetToken) {
		t.Fatalf("expired token verify err = %v, want ErrInvalidResetToken", err)
	}
	if err := svc.PruneExpiredPasswordResetTokens(); err != nil {
		t.Fatalf("PruneExpiredPasswordResetTokens: %v", err)
	}
	var remaining int
	if err := database.QueryRow(`SELECT COUNT(*) FROM password_resets`).Scan(&remaining); err != nil {
		t.Fatalf("count password_resets: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 remaining password_resets after prune, got %d", remaining)
	}
}

func TestPasswordResetRejectsServiceAccount(t *testing.T) {
	_, svc := setupAuthDB(t)
	sa, err := svc.CreateServiceAccount("ci-bot")
	if err != nil {
		t.Fatalf("CreateServiceAccount: %v", err)
	}
	if _, _, err := svc.CreatePasswordResetToken(sa.Email, PasswordResetTokenTTL); !errors.Is(err, ErrServiceAccountLogin) {
		t.Fatalf("CreatePasswordResetToken on service account = %v, want ErrServiceAccountLogin", err)
	}
	if err := svc.ResetPassword(sa.ID, "newpassword123"); !errors.Is(err, ErrServiceAccountLogin) {
		t.Fatalf("ResetPassword on service account = %v, want ErrServiceAccountLogin", err)
	}
}

func TestUpdateUserPasswordAlsoUnlocksAccount(t *testing.T) {
	_, svc := setupAuthDB(t)
	u, err := svc.CreateUser("locked@example.com", "Locked", "initialpass123", "editor", "locked")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	for i := 0; i < MaxLoginAttempts; i++ {
		if _, _, err := svc.RecordFailed2FAAttempt(u.ID); err != nil {
			t.Fatalf("RecordFailed2FAAttempt: %v", err)
		}
	}
	if err := svc.UpdateUser(u.ID, u.Name, u.DisplayName, u.Email, u.Slug, u.Role, "", "", "resetbypass123"); err != nil {
		t.Fatalf("UpdateUser: %v", err)
	}
	if _, err := svc.Authenticate(u.Email, "resetbypass123"); err != nil {
		t.Fatalf("Authenticate after UpdateUser password change failed: %v", err)
	}
}

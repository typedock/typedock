package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

const (
	// PasswordResetTokenTTL is the default lifetime of a one-time email password reset link.
	PasswordResetTokenTTL = 30 * time.Minute
)

var (
	// ErrInvalidResetToken is returned when a password reset token is missing, expired, or already used.
	ErrInvalidResetToken = errors.New("password reset link is invalid or has expired")
)

// CreatePasswordResetToken issues a single-use password reset token for a human user
// and stores only its SHA-256 hash in the password_resets table.
func (s *Service) CreatePasswordResetToken(email string, ttl time.Duration) (string, *User, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return "", nil, ErrUserNotFound
	}
	u, err := s.GetUserByEmail(email)
	if err != nil {
		return "", nil, err
	}
	if u.IsServiceAccount() {
		return "", nil, ErrServiceAccountLogin
	}
	if ttl <= 0 {
		ttl = PasswordResetTokenTTL
	}

	rawToken, err := randomHex(32)
	if err != nil {
		return "", nil, fmt.Errorf("generate reset token: %w", err)
	}
	now := time.Now().UTC()
	nowStr := core.FormatTime(now)
	expStr := core.FormatTime(now.Add(ttl))

	if _, err := s.db.Exec(`
		INSERT INTO password_resets (id, user_id, token_hash, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, core.NewID(), u.ID, hashToken(rawToken), expStr, nowStr); err != nil {
		return "", nil, fmt.Errorf("store password reset token: %w", err)
	}
	return rawToken, u, nil
}

// VerifyPasswordResetToken checks whether rawToken corresponds to an active, unused reset token
// and returns its owner without consuming the token.
func (s *Service) VerifyPasswordResetToken(rawToken string) (*User, error) {
	_, u, err := s.lookupValidResetToken(rawToken)
	return u, err
}

func (s *Service) lookupValidResetToken(rawToken string) (string, *User, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return "", nil, ErrInvalidResetToken
	}

	var (
		resetID    string
		userID     string
		expiresStr string
		usedAt     sql.NullString
	)
	err := s.db.QueryRow(`
		SELECT id, user_id, expires_at, used_at
		FROM password_resets
		WHERE token_hash = ?
		LIMIT 1
	`, hashToken(rawToken)).Scan(&resetID, &userID, &expiresStr, &usedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, ErrInvalidResetToken
		}
		return "", nil, err
	}
	if usedAt.Valid && strings.TrimSpace(usedAt.String) != "" {
		return "", nil, ErrInvalidResetToken
	}
	exp, err := core.ParseTime(expiresStr)
	if err != nil || !time.Now().UTC().Before(exp) {
		return "", nil, ErrInvalidResetToken
	}

	u, err := s.GetUserByID(userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return "", nil, ErrInvalidResetToken
		}
		return "", nil, err
	}
	if u.IsServiceAccount() {
		return "", nil, ErrInvalidResetToken
	}
	return resetID, u, nil
}

// ConsumePasswordResetToken atomically marks a valid reset token as used, sets the new password,
// clears any account lockout, invalidates other pending reset tokens for the user, and revokes
// all active sessions. Existing 2FA enrollment is intentionally preserved.
func (s *Service) ConsumePasswordResetToken(rawToken, newPassword string) (*User, error) {
	if len(newPassword) < 8 {
		return nil, errors.New("password must be at least 8 characters")
	}

	resetID, u, err := s.lookupValidResetToken(rawToken)
	if err != nil {
		return nil, err
	}

	hash, err := HashPassword(newPassword)
	if err != nil {
		return nil, err
	}

	nowStr := core.NowUTC()
	res, err := s.db.Exec(`
		UPDATE password_resets
		SET used_at = ?
		WHERE id = ? AND used_at IS NULL AND expires_at > ?
	`, nowStr, resetID, nowStr)
	if err != nil {
		return nil, fmt.Errorf("consume password reset token: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, ErrInvalidResetToken
	}

	if _, err := s.db.Exec(`
		UPDATE users
		SET password_hash = ?, login_attempts = 0, locked_until = NULL, updated_at = ?
		WHERE id = ?
	`, hash, nowStr, u.ID); err != nil {
		return nil, fmt.Errorf("update password: %w", err)
	}

	if err := s.InvalidatePasswordResetTokens(u.ID); err != nil {
		return nil, err
	}
	if err := s.RevokeUserSessions(u.ID); err != nil {
		return nil, err
	}

	u.PasswordHash = hash
	u.LoginAttempts = 0
	u.LockedUntil = ""
	u.UpdatedAt = nowStr
	return u, nil
}

// ResetPassword sets a new password for a human user, clears any account lockout,
// invalidates pending reset tokens, and revokes all active sessions.
func (s *Service) ResetPassword(userID, newPassword string) error {
	if len(newPassword) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	u, err := s.GetUserByID(userID)
	if err != nil {
		return err
	}
	if u.IsServiceAccount() {
		return ErrServiceAccountLogin
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	nowStr := core.NowUTC()
	if _, err := s.db.Exec(`
		UPDATE users
		SET password_hash = ?, login_attempts = 0, locked_until = NULL, updated_at = ?
		WHERE id = ?
	`, hash, nowStr, userID); err != nil {
		return err
	}
	if err := s.InvalidatePasswordResetTokens(userID); err != nil {
		return err
	}
	return s.RevokeUserSessions(userID)
}

// InvalidatePasswordResetTokens marks all unused reset tokens for userID as used.
func (s *Service) InvalidatePasswordResetTokens(userID string) error {
	_, err := s.db.Exec(
		`UPDATE password_resets SET used_at = ? WHERE user_id = ? AND used_at IS NULL`,
		core.NowUTC(), userID,
	)
	return err
}

// PruneExpiredPasswordResetTokens deletes expired or already-used password reset tokens.
func (s *Service) PruneExpiredPasswordResetTokens() error {
	_, err := s.db.Exec(
		`DELETE FROM password_resets WHERE expires_at < ? OR used_at IS NOT NULL`,
		core.NowUTC(),
	)
	return err
}

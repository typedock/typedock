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
	// MinPasswordLength is the minimum accepted password length in bytes.
	MinPasswordLength = 8
	// MaxPasswordBytes is the bcrypt input limit; longer passwords are rejected rather than truncated.
	MaxPasswordBytes = 72
)

var (
	// ErrInvalidResetToken is returned when a password reset token is missing, expired, or already used.
	ErrInvalidResetToken = errors.New("password reset link is invalid or has expired")
	// ErrConcurrentPasswordReset is returned when another password change raced with this reset.
	ErrConcurrentPasswordReset = errors.New("password was changed by another operation; request a new reset link")
	// ErrPasswordTooShort is returned when a password is shorter than MinPasswordLength.
	ErrPasswordTooShort = errors.New("password must be at least 8 characters")
	// ErrPasswordTooLong is returned when a password exceeds bcrypt's 72-byte limit.
	ErrPasswordTooLong = errors.New("password must be 72 bytes or fewer")
)

// CleanupError indicates that the primary account update succeeded, but one or more
// post-update cleanup steps (such as revoking sessions or invalidating reset tokens) failed.
type CleanupError struct {
	Action string
	Err    error
}

func (e *CleanupError) Error() string {
	if e == nil {
		return ""
	}
	if e.Action == "" {
		return fmt.Sprintf("post-update cleanup failed: %v", e.Err)
	}
	return fmt.Sprintf("%s, but post-update cleanup failed: %v", e.Action, e.Err)
}

func (e *CleanupError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ValidatePassword checks password length constraints, including bcrypt's 72-byte limit,
// without silently truncating input.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordLength {
		return ErrPasswordTooShort
	}
	if len([]byte(password)) > MaxPasswordBytes {
		return ErrPasswordTooLong
	}
	return nil
}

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

// CountRecentPasswordResetTokens returns how many reset tokens were issued for userID at or after since.
// Because this is DB-backed, per-account throttling works consistently across CGI and multi-worker FastCGI.
func (s *Service) CountRecentPasswordResetTokens(userID string, since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM password_resets WHERE user_id = ? AND created_at >= ?`,
		userID, core.FormatTime(since.UTC()),
	).Scan(&count)
	return count, err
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

// ConsumePasswordResetToken consumes a single-use reset token via a conditional update,
// then performs an optimistic compare-and-swap password update against the previously
// observed password hash so overlapping resets for the same account cannot overwrite
// each other without interactive database transactions.
//
// After the password update succeeds, all cleanup steps (invalidating sibling reset
// tokens and revoking sessions) are attempted independently; if any cleanup fails,
// both the updated user and a *CleanupError are returned so callers can report the
// saved state accurately. Existing 2FA enrollment is intentionally preserved.
func (s *Service) ConsumePasswordResetToken(rawToken, newPassword string) (*User, error) {
	if err := ValidatePassword(newPassword); err != nil {
		return nil, err
	}

	resetID, u, err := s.lookupValidResetToken(rawToken)
	if err != nil {
		return nil, err
	}
	prevHash := u.PasswordHash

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

	userRes, err := s.db.Exec(`
		UPDATE users
		SET password_hash = ?, login_attempts = 0, locked_until = NULL, updated_at = ?
		WHERE id = ? AND password_hash = ?
	`, hash, nowStr, u.ID, prevHash)
	if err != nil {
		return nil, fmt.Errorf("update password: %w", err)
	}
	userAffected, err := userRes.RowsAffected()
	if err != nil {
		return nil, err
	}
	if userAffected == 0 {
		return nil, ErrConcurrentPasswordReset
	}

	u.PasswordHash = hash
	u.LoginAttempts = 0
	u.LockedUntil = ""
	u.UpdatedAt = nowStr

	cleanupErr := errors.Join(
		s.InvalidatePasswordResetTokens(u.ID),
		s.RevokeUserSessions(u.ID),
	)
	if cleanupErr != nil {
		return u, &CleanupError{Action: "password updated", Err: cleanupErr}
	}
	return u, nil
}

// ResetPassword sets a new password for a human user, clears any account lockout,
// invalidates pending reset tokens, and revokes all active sessions.
// If the password update succeeds but post-update cleanup fails, a *CleanupError is returned.
func (s *Service) ResetPassword(userID, newPassword string) error {
	if err := ValidatePassword(newPassword); err != nil {
		return err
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
	res, err := s.db.Exec(`
		UPDATE users
		SET password_hash = ?, login_attempts = 0, locked_until = NULL, updated_at = ?
		WHERE id = ? AND password_hash = ?
	`, hash, nowStr, userID, u.PasswordHash)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrConcurrentPasswordReset
	}
	cleanupErr := errors.Join(
		s.InvalidatePasswordResetTokens(userID),
		s.RevokeUserSessions(userID),
	)
	if cleanupErr != nil {
		return &CleanupError{Action: "password updated", Err: cleanupErr}
	}
	return nil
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

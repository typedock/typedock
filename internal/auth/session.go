package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

const (
	SessionCookieName         = "typedock_session"
	SessionLifetime           = 7 * 24 * time.Hour
	Pending2FASessionLifetime = 15 * time.Minute
	MaxLoginAttempts          = 5
	LockoutDuration           = 15 * time.Minute

	serviceAccountPasswordSentinel = "!service-account-no-login!"
)

var (
	ErrInvalidCredentials  = errors.New("invalid email or password")
	ErrAccountLocked       = errors.New("account temporarily locked due to too many failed login attempts")
	ErrUserNotFound        = errors.New("user not found")
	ErrServiceAccountLogin = errors.New("service accounts cannot log in interactively")
)

// Service manages user accounts, password hashing, lockout, and DB-backed sessions.
type Service struct {
	db            *db.DB
	secret        string
	encryptionKey string

	totpMu        sync.Mutex
	usedTOTPSteps map[string]int64
}

// NewService creates a new auth.Service.
func NewService(database *db.DB, sessionSecret string) *Service {
	return &Service{
		db:            database,
		secret:        sessionSecret,
		usedTOTPSteps: make(map[string]int64),
	}
}

// SetEncryptionKey configures the key material used to encrypt TOTP secrets at rest.
// When unset, the service derives an encryption key from sessionSecret.
func (s *Service) SetEncryptionKey(key string) {
	s.encryptionKey = strings.TrimSpace(key)
}

// HashPassword validates password limits and hashes a plaintext password with bcrypt.
func HashPassword(password string) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// VerifyPassword compares a plaintext password against a bcrypt hash ($2a$, $2b$, $2y$).
func VerifyPassword(password, hash string) bool {
	if password == "" || hash == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// IsUserLocked reports whether u currently has an active lockout window.
func IsUserLocked(u *User) bool {
	if u == nil || u.LockedUntil == "" {
		return false
	}
	lockedAt, err := core.ParseTime(u.LockedUntil)
	return err == nil && time.Now().UTC().Before(lockedAt)
}

// Authenticate validates email + password, applying brute-force lockout rules.
func (s *Service) Authenticate(email, password string) (*User, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || password == "" {
		return nil, ErrInvalidCredentials
	}

	u, err := s.GetUserByEmail(email)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, ErrInvalidCredentials
		}
		return nil, err
	}

	// Service accounts are API-key-only and can never log in interactively.
	if u.IsServiceAccount() {
		return nil, ErrInvalidCredentials
	}

	// Check lockout; if a previous lockout window has expired, clear stale count.
	if u.LockedUntil != "" {
		if lockedAt, err := core.ParseTime(u.LockedUntil); err == nil {
			if time.Now().UTC().Before(lockedAt) {
				return nil, ErrAccountLocked
			}
			u.LoginAttempts = 0
			u.LockedUntil = ""
			_, _ = s.db.Exec(
				`UPDATE users SET login_attempts = 0, locked_until = NULL, updated_at = ? WHERE id = ?`,
				core.NowUTC(), u.ID,
			)
		}
	}

	if !VerifyPassword(password, u.PasswordHash) {
		_, locked, err := s.RecordFailed2FAAttempt(u.ID)
		if err != nil {
			return nil, err
		}
		if locked {
			return nil, ErrAccountLocked
		}
		return nil, ErrInvalidCredentials
	}

	now := core.NowUTC()
	if u.TwoFactorEnabled {
		// Defer clearing login_attempts until the TOTP challenge also succeeds so
		// repeated password logins cannot reset the 2FA brute-force counter.
		_, _ = s.db.Exec(
			`UPDATE users SET last_login_at = ?, updated_at = ? WHERE id = ?`,
			now, now, u.ID,
		)
	} else {
		_, _ = s.db.Exec(
			`UPDATE users SET login_attempts = 0, locked_until = NULL, last_login_at = ?, updated_at = ? WHERE id = ?`,
			now, now, u.ID,
		)
		u.LoginAttempts = 0
		u.LockedUntil = ""
	}
	u.LastLoginAt = now
	return u, nil
}

// RecordFailed2FAAttempt atomically increments users.login_attempts in the database so
// login and 2FA brute-force limits apply consistently across Standalone, FastCGI, and CGI workers.
// When attempts reach MaxLoginAttempts, locked_until is set and locked=true is returned.
func (s *Service) RecordFailed2FAAttempt(userID string) (attempts int, locked bool, err error) {
	now := core.NowUTC()
	lockedUntil := core.FormatTime(time.Now().UTC().Add(LockoutDuration))
	// Note: locked_until is placed before login_attempts in SET so MySQL's left-to-right
	// assignment evaluation matches SQLite/PostgreSQL old-row evaluation of `login_attempts + 1`.
	if _, err := s.db.Exec(
		`UPDATE users
		 SET locked_until = CASE WHEN login_attempts + 1 >= ? THEN ? ELSE locked_until END,
		     login_attempts = login_attempts + 1,
		     updated_at = ?
		 WHERE id = ?`,
		MaxLoginAttempts, lockedUntil, now, userID,
	); err != nil {
		return 0, false, err
	}
	if err := s.db.QueryRow(`SELECT login_attempts FROM users WHERE id = ? LIMIT 1`, userID).Scan(&attempts); err != nil {
		return 0, false, err
	}
	return attempts, attempts >= MaxLoginAttempts, nil
}

// ClearLoginAttempts resets login_attempts and locked_until for userID (e.g. after 2FA succeeds).
func (s *Service) ClearLoginAttempts(userID string) error {
	_, err := s.db.Exec(
		`UPDATE users SET login_attempts = 0, locked_until = NULL, updated_at = ? WHERE id = ?`,
		core.NowUTC(), userID,
	)
	return err
}

// CreateSession inserts a new verified session row and writes the session cookie to w.
func (s *Service) CreateSession(w http.ResponseWriter, r *http.Request, userID string) (string, error) {
	return s.CreateSessionWith2FA(w, r, userID, true)
}

// CreateSessionWith2FA inserts a new session row with explicit two_factor_verified state.
// Unverified pre-2FA sessions are restricted to Pending2FASessionLifetime (15 minutes).
func (s *Service) CreateSessionWith2FA(w http.ResponseWriter, r *http.Request, userID string, twoFactorVerified bool) (string, error) {
	u, err := s.GetUserByID(userID)
	if err != nil {
		return "", err
	}
	if u.IsServiceAccount() {
		return "", ErrServiceAccountLogin
	}

	rawToken, err := randomHex(32)
	if err != nil {
		return "", err
	}
	tokenHash := hashToken(rawToken)
	now := time.Now().UTC()
	lifetime := Pending2FASessionLifetime
	verifiedInt := 0
	if twoFactorVerified {
		lifetime = SessionLifetime
		verifiedInt = 1
	}
	expiresAt := now.Add(lifetime)

	ua := core.TruncateUTF8Bytes(r.UserAgent(), 500)

	_, err = s.db.Exec(`
		INSERT INTO sessions (id, user_id, token_hash, ip_address, user_agent, two_factor_verified, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, core.NewID(), userID, tokenHash, core.ClientIP(r), ua, verifiedInt, core.FormatTime(expiresAt), core.FormatTime(now))
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}

	s.setSessionCookie(w, r, rawToken, expiresAt, lifetime)
	return rawToken, nil
}

// MarkSession2FAVerified upgrades the current cookie session to two_factor_verified = 1.
// Prefer CompleteSession2FA in HTTP handlers to also rotate the session token.
func (s *Service) MarkSession2FAVerified(r *http.Request) error {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return errors.New("no active session")
	}
	expiresAt := time.Now().UTC().Add(SessionLifetime)
	_, err = s.db.Exec(
		`UPDATE sessions SET two_factor_verified = 1, expires_at = ? WHERE token_hash = ?`,
		core.FormatTime(expiresAt), hashToken(cookie.Value),
	)
	return err
}

// CompleteSession2FA upgrades the current session to two_factor_verified = 1, rotates the
// session token to prevent session fixation, extends its TTL to SessionLifetime, and reissues the cookie.
func (s *Service) CompleteSession2FA(w http.ResponseWriter, r *http.Request) error {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return errors.New("no active session")
	}
	newRawToken, err := randomHex(32)
	if err != nil {
		return err
	}
	newHash := hashToken(newRawToken)
	oldHash := hashToken(cookie.Value)
	expiresAt := time.Now().UTC().Add(SessionLifetime)
	res, err := s.db.Exec(
		`UPDATE sessions SET token_hash = ?, two_factor_verified = 1, expires_at = ? WHERE token_hash = ?`,
		newHash, core.FormatTime(expiresAt), oldHash,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("session not found")
	}
	s.setSessionCookie(w, r, newRawToken, expiresAt, SessionLifetime)
	return nil
}

// RevokeUserSessions deletes all active sessions belonging to userID.
func (s *Service) RevokeUserSessions(userID string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// AuthenticateRequest resolves the logged-in user from the session cookie, if valid.
func (s *Service) AuthenticateRequest(r *http.Request) (*User, string, error) {
	u, tok, _, err := s.AuthenticateRequestFull(r)
	return u, tok, err
}

// AuthenticateRequestFull resolves the logged-in user, session token, and 2FA verification flag.
func (s *Service) AuthenticateRequestFull(r *http.Request) (*User, string, bool, error) {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, "", false, nil
	}

	tokenHash := hashToken(cookie.Value)
	var sessionID, userID, expiresStr string
	var verifiedInt int
	err = s.db.QueryRow(`
		SELECT id, user_id, two_factor_verified, expires_at FROM sessions WHERE token_hash = ? LIMIT 1
	`, tokenHash).Scan(&sessionID, &userID, &verifiedInt, &expiresStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", false, nil
		}
		return nil, "", false, err
	}

	exp, err := core.ParseTime(expiresStr)
	if err != nil || time.Now().UTC().After(exp) {
		_, _ = s.db.Exec(`DELETE FROM sessions WHERE id = ?`, sessionID)
		return nil, "", false, nil
	}

	u, err := s.GetUserByID(userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, "", false, nil
		}
		return nil, "", false, err
	}
	if u.IsServiceAccount() {
		if _, delErr := s.db.Exec(`DELETE FROM sessions WHERE id = ?`, sessionID); delErr != nil {
			slog.Debug("delete service account session failed", "err", delErr)
		}
		return nil, "", false, nil
	}
	return u, cookie.Value, verifiedInt != 0, nil
}

// DestroySession deletes the session associated with the current request and clears the cookie.
func (s *Service) DestroySession(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		_, _ = s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hashToken(cookie.Value))
	}
	s.clearSessionCookie(w, r)
}

// PruneExpiredSessions removes expired sessions from the database.
func (s *Service) PruneExpiredSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at < ?`, core.NowUTC())
	return err
}

func (s *Service) setSessionCookie(w http.ResponseWriter, r *http.Request, value string, expires time.Time, lifetime time.Duration) {
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     cookiePath,
		Expires:  expires,
		MaxAge:   int(lifetime.Seconds()),
		HttpOnly: true,
		Secure:   core.IsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Service) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     cookiePath,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   core.IsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// GetUserByID retrieves a user by ID.
func (s *Service) GetUserByID(id string) (*User, error) {
	row := s.db.QueryRow(`SELECT `+userSelectColumns+` FROM users WHERE id = ? LIMIT 1`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	return u, err
}

// GetUserByEmail retrieves a user by case-insensitive email.
func (s *Service) GetUserByEmail(email string) (*User, error) {
	row := s.db.QueryRow(`SELECT `+userSelectColumns+` FROM users WHERE LOWER(email) = LOWER(?) LIMIT 1`, strings.TrimSpace(email))
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	return u, err
}

// GetUserBySlug retrieves a user by author slug.
func (s *Service) GetUserBySlug(slug string) (*User, error) {
	row := s.db.QueryRow(`SELECT `+userSelectColumns+` FROM users WHERE slug = ? LIMIT 1`, slug)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	return u, err
}

// ListUsers returns all users ordered by creation date.
func (s *Service) ListUsers() ([]*User, error) {
	rows, err := s.db.Query(`SELECT ` + userSelectColumns + ` FROM users ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateUser creates a new human user account.
func (s *Service) CreateUser(email, name, password, role, slug string) (*User, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || !strings.Contains(email, "@") {
		return nil, errors.New("valid email is required")
	}
	if err := ValidatePassword(password); err != nil {
		return nil, err
	}
	if !IsValidRole(role) {
		role = "contributor"
	}
	if name == "" {
		name = strings.Split(email, "@")[0]
	}
	if slug == "" {
		slug = slugifyBasic(name)
	}

	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}

	id := core.NewID()
	now := core.NowUTC()
	_, err = s.db.Exec(`
		INSERT INTO users (id, email, password_hash, name, display_name, slug, role, kind, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, email, hash, name, name, slug, role, UserKindHuman, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetUserByID(id)
}

// CreateServiceAccount creates a non-interactive service account (kind = "service").
// Service accounts cannot log in to the admin panel; their effective API permissions
// are strictly constrained by the scopes assigned to each API key.
func (s *Service) CreateServiceAccount(name string) (*User, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("service account name is required")
	}
	id := core.NewID()
	now := core.NowUTC()
	shortID := id
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	slug := "sa-" + slugifyBasic(name) + "-" + shortID
	email := fmt.Sprintf("sa-%s@service.typedock.local", id)
	_, err := s.db.Exec(`
		INSERT INTO users (id, email, password_hash, name, display_name, slug, role, kind, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, email, serviceAccountPasswordSentinel, name, name, slug, "admin", UserKindService, now, now)
	if err != nil {
		return nil, fmt.Errorf("create service account: %w", err)
	}
	return s.GetUserByID(id)
}

// FindOrCreateServiceAccount returns an existing service account matching name (case-insensitive)
// or creates a new one if none exists.
func (s *Service) FindOrCreateServiceAccount(name string) (*User, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("service account name is required")
	}
	row := s.db.QueryRow(
		`SELECT `+userSelectColumns+` FROM users WHERE kind = ? AND LOWER(name) = LOWER(?) LIMIT 1`,
		UserKindService, name,
	)
	u, err := scanUser(row)
	if err == nil && u != nil {
		return u, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return s.CreateServiceAccount(name)
}

// UpdateUser updates profile, role, and optionally password.
// When the password or role changes, all active sessions for the user are revoked.
// When the password or email changes, pending password reset tokens are invalidated.
func (s *Service) UpdateUser(id string, name, displayName, email, slug, role, bio, websiteURL, newPassword string) error {
	now := core.NowUTC()
	if !IsValidRole(role) {
		role = "contributor"
	}
	normalizedEmail := strings.ToLower(strings.TrimSpace(email))
	var prevRole, prevEmail string
	if prev, err := s.GetUserByID(id); err == nil && prev != nil {
		prevRole = prev.Role
		prevEmail = strings.ToLower(strings.TrimSpace(prev.Email))
		if prev.IsServiceAccount() && newPassword != "" {
			return ErrServiceAccountLogin
		}
	}

	if newPassword != "" {
		if err := ValidatePassword(newPassword); err != nil {
			return err
		}
		hash, err := HashPassword(newPassword)
		if err != nil {
			return err
		}
		_, err = s.db.Exec(`
			UPDATE users SET name = ?, display_name = ?, email = ?, slug = ?, role = ?, bio = ?, website_url = ?, password_hash = ?, login_attempts = 0, locked_until = NULL, updated_at = ?
			WHERE id = ?
		`, name, core.NullIfBlank(displayName), normalizedEmail, core.NullIfBlank(slug), role, core.NullIfBlank(bio), core.NullIfBlank(websiteURL), hash, now, id)
		if err != nil {
			return err
		}
		cleanupErr := errors.Join(
			s.InvalidatePasswordResetTokens(id),
			s.RevokeUserSessions(id),
		)
		if cleanupErr != nil {
			return &CleanupError{Action: "user and password updated", Err: cleanupErr}
		}
		return nil
	}
	_, err := s.db.Exec(`
		UPDATE users SET name = ?, display_name = ?, email = ?, slug = ?, role = ?, bio = ?, website_url = ?, updated_at = ?
		WHERE id = ?
	`, name, core.NullIfBlank(displayName), normalizedEmail, core.NullIfBlank(slug), role, core.NullIfBlank(bio), core.NullIfBlank(websiteURL), now, id)
	if err != nil {
		return err
	}
	var cleanupErrs []error
	if prevEmail != "" && prevEmail != normalizedEmail {
		cleanupErrs = append(cleanupErrs, s.InvalidatePasswordResetTokens(id))
	}
	if prevRole != "" && prevRole != role {
		cleanupErrs = append(cleanupErrs, s.RevokeUserSessions(id))
	}
	if cleanupErr := errors.Join(cleanupErrs...); cleanupErr != nil {
		return &CleanupError{Action: "user updated", Err: cleanupErr}
	}
	return nil
}

// DeleteUser removes a user by ID.
func (s *Service) DeleteUser(id string) error {
	_, err := s.db.Exec(`DELETE FROM users WHERE id = ?`, id)
	return err
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func slugifyBasic(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "user-" + core.NewID()[:8]
	}
	return out
}

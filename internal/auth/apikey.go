package auth

import (
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

var (
	ErrInvalidAPIKey  = errors.New("invalid or expired api key")
	ErrAPIKeyNotFound = errors.New("api key not found")
)

// APIKey represents a stored Bearer API key in the `api_keys` table.
type APIKey struct {
	ID          string   `json:"id"`
	UserID      string   `json:"user_id"`
	Name        string   `json:"name"`
	KeyPrefix   string   `json:"key_prefix"`
	Permissions []string `json:"permissions"`
	Purpose     string   `json:"purpose,omitempty"`
	CreatedBy   string   `json:"created_by,omitempty"`
	ExpiresAt   string   `json:"expires_at,omitempty"`
	LastUsedAt  string   `json:"last_used_at,omitempty"`
	CreatedAt   string   `json:"created_at"`
}

// APIKeyCreateOptions configures API key issuance.
type APIKeyCreateOptions struct {
	UserID          string
	Name            string
	Permissions     []string
	Purpose         string
	CreatedBy       string
	ExpiresAt       string
	RequireScopes   bool
	RequireMetadata bool
	ValidateScopes  bool
}

// IsUnrestricted reports whether the key grants all permissions of its owning user
// (either empty permissions or containing the legacy "*" wildcard).
func (k *APIKey) IsUnrestricted() bool {
	if k == nil {
		return false
	}
	return len(k.Permissions) == 0 || slices.Contains(k.Permissions, "*")
}

// Allows checks whether the key's permission scope allows perm.
// Empty permissions or "*" grants all permissions permitted by the owning user's RBAC role.
func (k *APIKey) Allows(perm string) bool {
	if k == nil {
		return false
	}
	if k.IsUnrestricted() {
		return true
	}
	return slices.Contains(k.Permissions, perm)
}

// ParseExpiry parses a relative duration (e.g. "90d", "24h", "30m", "1y") or an absolute
// RFC3339 / YYYY-MM-DD timestamp into a future UTC time.
func ParseExpiry(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("expires is required (e.g. 90d, 24h, or RFC3339 timestamp)")
	}
	now := time.Now().UTC()
	lower := strings.ToLower(s)
	if len(lower) >= 2 {
		suffix := lower[len(lower)-1]
		numPart := lower[:len(lower)-1]
		if suffix == 'd' || suffix == 'y' {
			n, err := strconv.Atoi(numPart)
			if err != nil || n <= 0 {
				return time.Time{}, fmt.Errorf("invalid relative expiry %q", raw)
			}
			days := n
			if suffix == 'y' {
				days = n * 365
			}
			return now.Add(time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if dur, err := time.ParseDuration(lower); err == nil {
		if dur <= 0 {
			return time.Time{}, fmt.Errorf("expiry duration must be positive: %q", raw)
		}
		return now.Add(dur), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		t = t.UTC()
		if !t.After(now) {
			return time.Time{}, fmt.Errorf("expiry timestamp must be in the future: %q", raw)
		}
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		t = t.UTC().Add(24*time.Hour - time.Second)
		if !t.After(now) {
			return time.Time{}, fmt.Errorf("expiry date must be in the future: %q", raw)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid expiry %q (use e.g. 90d, 24h, YYYY-MM-DD, or RFC3339)", raw)
}

// CreateAPIKey generates a new `td_` Bearer API key, stores its SHA-256 hash in `api_keys`,
// and returns the plaintext key once alongside the stored metadata.
func (s *Service) CreateAPIKey(userID, name string, perms []string, expiresAt string) (string, *APIKey, error) {
	return s.CreateAPIKeyWithOptions(APIKeyCreateOptions{
		UserID:      userID,
		Name:        name,
		Permissions: perms,
		ExpiresAt:   expiresAt,
	})
}

// CreateAPIKeyWithOptions generates a new `td_` Bearer API key with optional scope and metadata checks.
func (s *Service) CreateAPIKeyWithOptions(opts APIKeyCreateOptions) (string, *APIKey, error) {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return "", nil, errors.New("api key name is required")
	}
	if opts.UserID == "" {
		return "", nil, errors.New("user_id is required")
	}
	purpose := strings.TrimSpace(opts.Purpose)
	createdBy := strings.TrimSpace(opts.CreatedBy)
	expiresAt := strings.TrimSpace(opts.ExpiresAt)
	if opts.RequireMetadata {
		if purpose == "" {
			return "", nil, errors.New("api key purpose is required")
		}
		if createdBy == "" {
			return "", nil, errors.New("api key created_by is required")
		}
		if expiresAt == "" {
			return "", nil, errors.New("api key expires_at is required")
		}
	}

	cleanedPerms := make([]string, 0, len(opts.Permissions))
	for _, p := range opts.Permissions {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if opts.RequireScopes && p == "*" {
			return "", nil, errors.New("wildcard scope '*' is not allowed when explicit scopes are required")
		}
		if opts.ValidateScopes && !IsValidScope(p) {
			return "", nil, fmt.Errorf("unknown scope %q", p)
		}
		if !slices.Contains(cleanedPerms, p) {
			cleanedPerms = append(cleanedPerms, p)
		}
	}
	if opts.RequireScopes && len(cleanedPerms) == 0 {
		return "", nil, errors.New("at least one explicit scope is required")
	}

	randPart, err := randomHex(32)
	if err != nil {
		return "", nil, err
	}
	plainKey := "td_" + randPart
	prefix := plainKey[:8]
	keyHash := hashToken(plainKey)

	var permsJSON any
	if len(cleanedPerms) > 0 {
		b, err := json.Marshal(cleanedPerms)
		if err != nil {
			return "", nil, fmt.Errorf("marshal api key permissions: %w", err)
		}
		permsJSON = string(b)
	}
	var exp any
	if expiresAt != "" {
		exp = expiresAt
	}

	id := core.NewID()
	now := core.NowUTC()
	_, err = s.db.Exec(`
		INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, permissions, purpose, created_by, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, opts.UserID, name, keyHash, prefix, permsJSON, core.NullIfBlank(purpose), core.NullIfBlank(createdBy), exp, now)
	if err != nil {
		return "", nil, fmt.Errorf("create api key: %w", err)
	}
	return plainKey, &APIKey{
		ID:          id,
		UserID:      opts.UserID,
		Name:        name,
		KeyPrefix:   prefix,
		Permissions: cleanedPerms,
		Purpose:     purpose,
		CreatedBy:   createdBy,
		ExpiresAt:   expiresAt,
		CreatedAt:   now,
	}, nil
}

// AuthenticateAPIKey validates a raw `td_...` API key and returns the owning user and key record.
func (s *Service) AuthenticateAPIKey(rawKey string) (*User, *APIKey, error) {
	rawKey = strings.TrimSpace(rawKey)
	if len(rawKey) < 16 || !strings.HasPrefix(rawKey, "td_") {
		return nil, nil, ErrInvalidAPIKey
	}
	prefix := rawKey[:8]
	wantHash := hashToken(rawKey)

	rows, err := s.db.Query(`
		SELECT id, user_id, name, key_hash, key_prefix, permissions, purpose, created_by, expires_at, last_used_at, created_at
		FROM api_keys WHERE key_prefix = ?
	`, prefix)
	if err != nil {
		return nil, nil, err
	}
	var matched *APIKey
	for rows.Next() {
		var (
			k          APIKey
			storedHash string
			permsStr   sql.NullString
			purpose    sql.NullString
			createdBy  sql.NullString
			expStr     sql.NullString
			lastUsed   sql.NullString
		)
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &storedHash, &k.KeyPrefix, &permsStr, &purpose, &createdBy, &expStr, &lastUsed, &k.CreatedAt); err != nil {
			if closeErr := rows.Close(); closeErr != nil {
				slog.Debug("close api key rows failed", "err", closeErr)
			}
			return nil, nil, err
		}
		if hmac.Equal([]byte(storedHash), []byte(wantHash)) {
			if permsStr.Valid && strings.TrimSpace(permsStr.String) != "" {
				// Fail closed on corrupted permission JSON rather than degrading to wildcard [].
				if err := json.Unmarshal([]byte(permsStr.String), &k.Permissions); err != nil {
					if closeErr := rows.Close(); closeErr != nil {
						slog.Debug("close api key rows failed", "err", closeErr)
					}
					return nil, nil, ErrInvalidAPIKey
				}
			}
			k.Purpose = strings.TrimSpace(purpose.String)
			k.CreatedBy = strings.TrimSpace(createdBy.String)
			k.ExpiresAt = strings.TrimSpace(expStr.String)
			k.LastUsedAt = lastUsed.String
			cp := k
			matched = &cp
			break
		}
	}
	if closeErr := rows.Close(); closeErr != nil {
		slog.Debug("close api key rows failed", "err", closeErr)
	}
	if matched == nil {
		return nil, nil, ErrInvalidAPIKey
	}

	// Fail closed on unparseable or expired timestamps.
	if matched.ExpiresAt != "" {
		exp, err := core.ParseTime(matched.ExpiresAt)
		if err != nil || time.Now().UTC().After(exp) {
			return nil, nil, ErrInvalidAPIKey
		}
	}

	u, err := s.GetUserByID(matched.UserID)
	if err != nil || IsUserLocked(u) {
		return nil, nil, ErrInvalidAPIKey
	}

	now := core.NowUTC()
	if _, execErr := s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, now, matched.ID); execErr != nil {
		slog.Debug("update api key last_used_at failed", "err", execErr)
	}
	matched.LastUsedAt = now
	return u, matched, nil
}

// AuthenticateBearerRequest extracts a Bearer token (supporting FastCGI REDIRECT_HTTP_AUTHORIZATION)
// and validates it as an API key.
func (s *Service) AuthenticateBearerRequest(r *http.Request) (*User, *APIKey, error) {
	hdr := strings.TrimSpace(core.AuthorizationHeader(r))
	if len(hdr) < 7 || !strings.EqualFold(hdr[:7], "Bearer ") {
		return nil, nil, ErrInvalidAPIKey
	}
	return s.AuthenticateAPIKey(strings.TrimSpace(hdr[7:]))
}

// GetAPIKeyByID retrieves metadata for a single API key by ID.
func (s *Service) GetAPIKeyByID(id string) (*APIKey, error) {
	var (
		k         APIKey
		permsStr  sql.NullString
		purpose   sql.NullString
		createdBy sql.NullString
		expStr    sql.NullString
		lastUsed  sql.NullString
	)
	err := s.db.QueryRow(`
		SELECT id, user_id, name, key_prefix, permissions, purpose, created_by, expires_at, last_used_at, created_at
		FROM api_keys WHERE id = ? LIMIT 1
	`, id).Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &permsStr, &purpose, &createdBy, &expStr, &lastUsed, &k.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAPIKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	if permsStr.Valid && strings.TrimSpace(permsStr.String) != "" {
		if err := json.Unmarshal([]byte(permsStr.String), &k.Permissions); err != nil {
			return nil, fmt.Errorf("decode api key permissions: %w", err)
		}
	}
	k.Purpose = strings.TrimSpace(purpose.String)
	k.CreatedBy = strings.TrimSpace(createdBy.String)
	k.ExpiresAt = strings.TrimSpace(expStr.String)
	k.LastUsedAt = lastUsed.String
	return &k, nil
}

// ListAPIKeys returns API keys for userID (or all keys if userID is empty).
func (s *Service) ListAPIKeys(userID string) ([]*APIKey, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if userID != "" {
		rows, err = s.db.Query(`
			SELECT id, user_id, name, key_prefix, permissions, purpose, created_by, expires_at, last_used_at, created_at
			FROM api_keys WHERE user_id = ? ORDER BY created_at DESC
		`, userID)
	} else {
		rows, err = s.db.Query(`
			SELECT id, user_id, name, key_prefix, permissions, purpose, created_by, expires_at, last_used_at, created_at
			FROM api_keys ORDER BY created_at DESC
		`)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Debug("close list api keys rows failed", "err", closeErr)
		}
	}()

	var out []*APIKey
	for rows.Next() {
		var (
			k         APIKey
			permsStr  sql.NullString
			purpose   sql.NullString
			createdBy sql.NullString
			expStr    sql.NullString
			lastUsed  sql.NullString
		)
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &permsStr, &purpose, &createdBy, &expStr, &lastUsed, &k.CreatedAt); err != nil {
			return nil, err
		}
		if permsStr.Valid && strings.TrimSpace(permsStr.String) != "" {
			if uerr := json.Unmarshal([]byte(permsStr.String), &k.Permissions); uerr != nil {
				slog.Debug("decode api key permissions failed", "id", k.ID, "err", uerr)
			}
		}
		k.Purpose = strings.TrimSpace(purpose.String)
		k.CreatedBy = strings.TrimSpace(createdBy.String)
		k.ExpiresAt = strings.TrimSpace(expStr.String)
		k.LastUsedAt = lastUsed.String
		out = append(out, &k)
	}
	return out, rows.Err()
}

// RevokeAPIKey deletes an API key by ID. If userID is non-empty, only deletes if owned by userID.
func (s *Service) RevokeAPIKey(id, userID string) error {
	if userID != "" {
		_, err := s.db.Exec(`DELETE FROM api_keys WHERE id = ? AND user_id = ?`, id, userID)
		return err
	}
	_, err := s.db.Exec(`DELETE FROM api_keys WHERE id = ?`, id)
	return err
}

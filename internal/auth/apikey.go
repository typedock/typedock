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
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

var (
	ErrInvalidAPIKey = errors.New("invalid or expired api key")
)

// APIKey represents a stored Bearer API key in the `api_keys` table.
type APIKey struct {
	ID          string   `json:"id"`
	UserID      string   `json:"user_id"`
	Name        string   `json:"name"`
	KeyPrefix   string   `json:"key_prefix"`
	Permissions []string `json:"permissions"`
	ExpiresAt   string   `json:"expires_at,omitempty"`
	LastUsedAt  string   `json:"last_used_at,omitempty"`
	CreatedAt   string   `json:"created_at"`
}

// Allows checks whether the key's permission scope allows perm.
// Empty permissions or "*" grants all permissions permitted by the owning user's RBAC role.
func (k *APIKey) Allows(perm string) bool {
	if k == nil {
		return false
	}
	if len(k.Permissions) == 0 || slices.Contains(k.Permissions, "*") {
		return true
	}
	return slices.Contains(k.Permissions, perm)
}

// CreateAPIKey generates a new `td_` Bearer API key, stores its SHA-256 hash in `api_keys`,
// and returns the plaintext key once alongside the stored metadata.
func (s *Service) CreateAPIKey(userID, name string, perms []string, expiresAt string) (string, *APIKey, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil, errors.New("api key name is required")
	}
	if userID == "" {
		return "", nil, errors.New("user_id is required")
	}
	randPart, err := randomHex(32)
	if err != nil {
		return "", nil, err
	}
	plainKey := "td_" + randPart
	prefix := plainKey[:8]
	keyHash := hashToken(plainKey)

	var permsJSON any
	if len(perms) > 0 {
		b, _ := json.Marshal(perms)
		permsJSON = string(b)
	}
	var exp any
	if strings.TrimSpace(expiresAt) != "" {
		exp = strings.TrimSpace(expiresAt)
	}

	id := core.NewID()
	now := core.NowUTC()
	_, err = s.db.Exec(`
		INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, permissions, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, id, userID, name, keyHash, prefix, permsJSON, exp, now)
	if err != nil {
		return "", nil, fmt.Errorf("create api key: %w", err)
	}
	return plainKey, &APIKey{
		ID:          id,
		UserID:      userID,
		Name:        name,
		KeyPrefix:   prefix,
		Permissions: perms,
		ExpiresAt:   strings.TrimSpace(expiresAt),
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
		SELECT id, user_id, name, key_hash, key_prefix, permissions, expires_at, last_used_at, created_at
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
			expStr     sql.NullString
			lastUsed   sql.NullString
		)
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &storedHash, &k.KeyPrefix, &permsStr, &expStr, &lastUsed, &k.CreatedAt); err != nil {
			_ = rows.Close()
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
			k.ExpiresAt = strings.TrimSpace(expStr.String)
			k.LastUsedAt = lastUsed.String
			cp := k
			matched = &cp
			break
		}
	}
	_ = rows.Close()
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
	_, _ = s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, now, matched.ID)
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

// ListAPIKeys returns API keys for userID (or all keys if userID is empty).
func (s *Service) ListAPIKeys(userID string) ([]*APIKey, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if userID != "" {
		rows, err = s.db.Query(`
			SELECT id, user_id, name, key_prefix, permissions, expires_at, last_used_at, created_at
			FROM api_keys WHERE user_id = ? ORDER BY created_at DESC
		`, userID)
	} else {
		rows, err = s.db.Query(`
			SELECT id, user_id, name, key_prefix, permissions, expires_at, last_used_at, created_at
			FROM api_keys ORDER BY created_at DESC
		`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*APIKey
	for rows.Next() {
		var (
			k        APIKey
			permsStr sql.NullString
			expStr   sql.NullString
			lastUsed sql.NullString
		)
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &permsStr, &expStr, &lastUsed, &k.CreatedAt); err != nil {
			return nil, err
		}
		if permsStr.Valid && permsStr.String != "" {
			_ = json.Unmarshal([]byte(permsStr.String), &k.Permissions)
		}
		k.ExpiresAt = expStr.String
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

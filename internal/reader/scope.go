package reader

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"golang.org/x/crypto/bcrypt"
)

const (
	UnlockTypePasscode = "passcode"
	UnlockTypeForm     = "form"
	UnlockTypeExternal = "external"

	// ReservedPostScopePrefix is reserved exclusively for Go core per-post passcodes.
	ReservedPostScopePrefix = "post:"

	DefaultScopeTTLSeconds = 30 * 24 * 3600 // 30 days
)

var (
	validScopeNameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,159}$`)
	validScopePatternRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,158}\*?$`)
)

// Scope defines a reusable reader access scope (e.g. "lead:whitepapers", "plan:pro").
type Scope struct {
	ID           string
	Name         string
	Scope        string
	UnlockType   string // "passcode" | "form" | "external"
	PasscodeHash string
	PasscodeVer  string
	FormSlug     string
	CTALabel     string
	CTAURL       string
	TTLSeconds   int
	CreatedAt    string
	UpdatedAt    string
}

// ScopeInput carries user input for creating or updating a reader scope.
type ScopeInput struct {
	Name          string
	Scope         string
	UnlockType    string
	Passcode      string // Plaintext passcode; hashed on save. Blank preserves existing hash on Update.
	ClearPasscode bool
	FormSlug      string
	CTALabel      string
	CTAURL        string
	TTLSeconds    int
}

// ScopeService manages CRUD operations on the reader_scopes table.
type ScopeService struct {
	db *db.DB
}

func NewScopeService(database *db.DB) *ScopeService {
	return &ScopeService{db: database}
}

// NormalizeScope trims and lowercases a scope identifier.
func NormalizeScope(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// IsValidScopeName checks whether s is a valid concrete scope identifier (no wildcards).
func IsValidScopeName(s string) bool {
	s = NormalizeScope(s)
	return s != "" && !strings.Contains(s, "*") && validScopeNameRe.MatchString(s)
}

// ValidateManifestReaderScopes enforces the Go core security boundary on plugin.json reader_scopes declarations:
// - Bare "*" (all scopes) is forbidden; wildcards must have a namespace prefix (e.g. "lead:*").
// - The core-reserved "post:" prefix is forbidden for all plugins.
func ValidateManifestReaderScopes(patterns []string) error {
	for _, raw := range patterns {
		p := NormalizeScope(raw)
		if p == "" {
			return errors.New("reader_scopes contains an empty entry")
		}
		if p == "*" {
			return errors.New(`reader_scopes cannot contain bare "*" wildcard; specify a namespace prefix like "lead:*"`)
		}
		if strings.HasPrefix(p, ReservedPostScopePrefix) {
			return fmt.Errorf("reader_scopes cannot claim reserved core prefix %q", ReservedPostScopePrefix)
		}
		if strings.Contains(p, "*") {
			if !strings.HasSuffix(p, ":*") || strings.Count(p, "*") != 1 {
				return fmt.Errorf("reader_scopes wildcard %q must use \"namespace:*\" format", raw)
			}
			prefix := strings.TrimSuffix(p, ":*")
			if !validScopeNameRe.MatchString(prefix) {
				return fmt.Errorf("invalid reader_scopes prefix %q", raw)
			}
			continue
		}
		if !validScopeNameRe.MatchString(p) {
			return fmt.Errorf("invalid reader_scopes entry %q", raw)
		}
	}
	return nil
}

// FilterAllowedScopes filters candidate scopes emitted by a plugin against its manifest reader_scopes ceiling.
// Core-reserved "post:*" scopes are always dropped.
func FilterAllowedScopes(candidates []string, allowedPatterns []string) (allowed []string, dropped []string) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if len(allowedPatterns) == 0 {
		for _, c := range candidates {
			if s := NormalizeScope(c); s != "" {
				dropped = append(dropped, s)
			}
		}
		return nil, dropped
	}
	seen := make(map[string]bool, len(candidates))
	for _, raw := range candidates {
		s := NormalizeScope(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		if !IsValidScopeName(s) || strings.HasPrefix(s, ReservedPostScopePrefix) {
			dropped = append(dropped, s)
			continue
		}
		if scopeMatchesPatterns(s, allowedPatterns) {
			allowed = append(allowed, s)
		} else {
			dropped = append(dropped, s)
		}
	}
	return allowed, dropped
}

// MatchAnyScope reports whether any held scope matches any required pattern (exact match or trailing "*" wildcard).
func MatchAnyScope(heldScopes []string, requiredPatterns []string) bool {
	if len(heldScopes) == 0 || len(requiredPatterns) == 0 {
		return false
	}
	for _, held := range heldScopes {
		h := NormalizeScope(held)
		if h == "" {
			continue
		}
		if scopeMatchesPatterns(h, requiredPatterns) {
			return true
		}
	}
	return false
}

func scopeMatchesPatterns(scope string, patterns []string) bool {
	for _, raw := range patterns {
		p := NormalizeScope(raw)
		if p == "" || p == "*" {
			continue
		}
		if strings.HasSuffix(p, "*") {
			prefix := strings.TrimSuffix(p, "*")
			if prefix != "" && strings.HasPrefix(scope, prefix) {
				return true
			}
			continue
		}
		if scope == p {
			return true
		}
	}
	return false
}

// SanitizeAttributes restricts plugin-supplied analytics attributes to small, flat, primitive key-value maps
// and blocks obvious raw-PII key names.
func SanitizeAttributes(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	const (
		maxKeys   = 16
		maxValLen = 128
	)
	out := make(map[string]any)
	for rawKey, val := range in {
		if len(out) >= maxKeys {
			break
		}
		k := strings.TrimSpace(rawKey)
		if k == "" || len(k) > 64 {
			continue
		}
		lk := strings.ToLower(k)
		if lk == "email" || lk == "mail" || lk == "phone" || lk == "tel" || lk == "password" || lk == "passcode" {
			continue
		}
		switch v := val.(type) {
		case string:
			v = strings.TrimSpace(v)
			if len(v) > maxValLen {
				v = v[:maxValLen]
			}
			out[k] = v
		case bool, int, int64, float64:
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *ScopeService) List() ([]*Scope, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT id, name, scope, unlock_type, passcode_hash, passcode_ver,
		       form_slug, cta_label, cta_url, ttl_seconds, created_at, updated_at
		FROM reader_scopes
		ORDER BY name ASC, scope ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Debug("close reader_scopes rows failed", "err", cerr)
		}
	}()
	var out []*Scope
	for rows.Next() {
		sc, err := scanScope(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *ScopeService) GetByID(id string) (*Scope, error) {
	if s == nil || s.db == nil || strings.TrimSpace(id) == "" {
		return nil, nil
	}
	row := s.db.QueryRow(`
		SELECT id, name, scope, unlock_type, passcode_hash, passcode_ver,
		       form_slug, cta_label, cta_url, ttl_seconds, created_at, updated_at
		FROM reader_scopes WHERE id = ? LIMIT 1
	`, id)
	sc, err := scanScope(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sc, err
}

func (s *ScopeService) GetByScope(scopeName string) (*Scope, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	norm := NormalizeScope(scopeName)
	if norm == "" {
		return nil, nil
	}
	row := s.db.QueryRow(`
		SELECT id, name, scope, unlock_type, passcode_hash, passcode_ver,
		       form_slug, cta_label, cta_url, ttl_seconds, created_at, updated_at
		FROM reader_scopes WHERE scope = ? LIMIT 1
	`, norm)
	sc, err := scanScope(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sc, err
}

func (s *ScopeService) FindByFormSlug(formSlug string) ([]*Scope, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	formSlug = strings.TrimSpace(formSlug)
	if formSlug == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT id, name, scope, unlock_type, passcode_hash, passcode_ver,
		       form_slug, cta_label, cta_url, ttl_seconds, created_at, updated_at
		FROM reader_scopes
		WHERE unlock_type = 'form' AND form_slug = ?
		ORDER BY scope ASC
	`, formSlug)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Debug("close reader_scopes rows failed", "err", cerr)
		}
	}()
	var out []*Scope
	for rows.Next() {
		sc, err := scanScope(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *ScopeService) Create(in ScopeInput) (*Scope, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("scope service unavailable")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	scopeID := NormalizeScope(in.Scope)
	if !IsValidScopeName(scopeID) {
		return nil, errors.New("scope must contain only lowercase letters, digits, '.', '_', '-', or ':'")
	}
	if strings.HasPrefix(scopeID, ReservedPostScopePrefix) {
		return nil, fmt.Errorf("scope cannot start with reserved prefix %q", ReservedPostScopePrefix)
	}
	unlockType := normalizeUnlockType(in.UnlockType)
	ttl := in.TTLSeconds
	if ttl <= 0 {
		ttl = DefaultScopeTTLSeconds
	}

	var hashStr, verStr string
	if unlockType == UnlockTypePasscode {
		plain := strings.TrimSpace(in.Passcode)
		if plain == "" {
			return nil, errors.New("passcode is required for passcode unlock type")
		}
		b, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
		hashStr = string(b)
		verStr = randomVerHex()
	}

	ctaURL := sanitizeScopeCTAURL(in.CTAURL)
	now := core.NowUTC()
	id := core.NewID()

	_, err := s.db.Exec(`
		INSERT INTO reader_scopes (
			id, name, scope, unlock_type, passcode_hash, passcode_ver,
			form_slug, cta_label, cta_url, ttl_seconds, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, name, scopeID, unlockType, hashStr, verStr,
		strings.TrimSpace(in.FormSlug), strings.TrimSpace(in.CTALabel), ctaURL, ttl, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetByID(id)
}

func (s *ScopeService) Update(id string, in ScopeInput) (*Scope, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("scope service unavailable")
	}
	existing, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, errors.New("scope not found")
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = existing.Name
	}
	scopeID := NormalizeScope(in.Scope)
	if scopeID == "" {
		scopeID = existing.Scope
	}
	if !IsValidScopeName(scopeID) {
		return nil, errors.New("scope must contain only lowercase letters, digits, '.', '_', '-', or ':'")
	}
	if strings.HasPrefix(scopeID, ReservedPostScopePrefix) {
		return nil, fmt.Errorf("scope cannot start with reserved prefix %q", ReservedPostScopePrefix)
	}
	unlockType := normalizeUnlockType(in.UnlockType)
	ttl := in.TTLSeconds
	if ttl <= 0 {
		ttl = existing.TTLSeconds
		if ttl <= 0 {
			ttl = DefaultScopeTTLSeconds
		}
	}

	hashStr := existing.PasscodeHash
	verStr := existing.PasscodeVer
	if unlockType != UnlockTypePasscode || in.ClearPasscode {
		hashStr = ""
		verStr = ""
	}
	if unlockType == UnlockTypePasscode {
		if plain := strings.TrimSpace(in.Passcode); plain != "" {
			if hashStr != "" && bcrypt.CompareHashAndPassword([]byte(hashStr), []byte(plain)) == nil {
				if verStr == "" {
					verStr = randomVerHex()
				}
			} else {
				b, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
				if err != nil {
					return nil, err
				}
				hashStr = string(b)
				verStr = randomVerHex()
			}
		} else if hashStr == "" {
			return nil, errors.New("passcode is required for passcode unlock type")
		}
	}

	ctaURL := sanitizeScopeCTAURL(in.CTAURL)
	now := core.NowUTC()
	_, err = s.db.Exec(`
		UPDATE reader_scopes SET
			name = ?, scope = ?, unlock_type = ?, passcode_hash = ?, passcode_ver = ?,
			form_slug = ?, cta_label = ?, cta_url = ?, ttl_seconds = ?, updated_at = ?
		WHERE id = ?
	`, name, scopeID, unlockType, hashStr, verStr,
		strings.TrimSpace(in.FormSlug), strings.TrimSpace(in.CTALabel), ctaURL, ttl, now, id)
	if err != nil {
		return nil, err
	}
	return s.GetByID(id)
}

func (s *ScopeService) Delete(id string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM reader_scopes WHERE id = ?`, id)
	return err
}

func normalizeUnlockType(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case UnlockTypeForm:
		return UnlockTypeForm
	case UnlockTypeExternal:
		return UnlockTypeExternal
	default:
		return UnlockTypePasscode
	}
}

func sanitizeScopeCTAURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// Allow {return_to} and {{return_to}} placeholders while preventing javascript:/data: schemes.
	check := strings.ReplaceAll(raw, "{{return_to}}", "https://example.invalid")
	check = strings.ReplaceAll(check, "{return_to}", "https://example.invalid")
	if core.SanitizeSafeURL(check, false) == "" {
		return ""
	}
	return raw
}

func scanScope(scanner interface{ Scan(dest ...any) error }) (*Scope, error) {
	var sc Scope
	err := scanner.Scan(
		&sc.ID, &sc.Name, &sc.Scope, &sc.UnlockType, &sc.PasscodeHash, &sc.PasscodeVer,
		&sc.FormSlug, &sc.CTALabel, &sc.CTAURL, &sc.TTLSeconds, &sc.CreatedAt, &sc.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &sc, nil
}

func randomVerHex() string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return "v1"
	}
	return hex.EncodeToString(buf)
}

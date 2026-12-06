package embed

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

const (
	CacheNamespace  = "embeds"
	DefaultCacheTTL = 3600 // 60 minutes
	MaxCacheTTL     = 86400 * 7
	DefaultCount    = 5
	MaxCount        = 50
)

// SupportedSourceTypes returns the Phase-1 data source types selectable in Admin UI.
func SupportedSourceTypes() []string {
	return []string{"posts", "pages"}
}

// SourceConfig controls which content items are loaded into an embed.
type SourceConfig struct {
	Count        int    `json:"count,omitempty"`
	CategorySlug string `json:"category_slug,omitempty"`
	TagSlug      string `json:"tag_slug,omitempty"`
	ParentID     string `json:"parent_id,omitempty"`
}

// StyleConfig controls per-embed visual tokens and display toggles.
type StyleConfig struct {
	AccentColor  string `json:"accent_color,omitempty"`
	TextColor    string `json:"text_color,omitempty"`
	MutedColor   string `json:"muted_color,omitempty"`
	BgColor      string `json:"bg_color,omitempty"`
	CardBgColor  string `json:"card_bg_color,omitempty"`
	BorderColor  string `json:"border_color,omitempty"`
	BorderRadius string `json:"border_radius,omitempty"`
	FontFamily   string `json:"font_family,omitempty"`
	ShowDate     *bool  `json:"show_date,omitempty"`
	ShowCategory *bool  `json:"show_category,omitempty"`
	ShowExcerpt  *bool  `json:"show_excerpt,omitempty"`
}

// ShowDateEnabled returns whether item dates should be displayed (defaults to true).
func (sc StyleConfig) ShowDateEnabled() bool {
	if sc.ShowDate == nil {
		return true
	}
	return *sc.ShowDate
}

// ShowCategoryEnabled returns whether item category badges should be displayed (defaults to true).
func (sc StyleConfig) ShowCategoryEnabled() bool {
	if sc.ShowCategory == nil {
		return true
	}
	return *sc.ShowCategory
}

// ShowExcerptEnabled returns whether item excerpts should be displayed (defaults to false).
func (sc StyleConfig) ShowExcerptEnabled() bool {
	if sc.ShowExcerpt == nil {
		return false
	}
	return *sc.ShowExcerpt
}

// Embed models a persisted row in the `embeds` table.
type Embed struct {
	ID              string
	Name            string
	Slug            string
	Template        string
	SourceType      string
	SourceConfig    SourceConfig
	StyleConfig     StyleConfig
	CustomCSS       string
	InheritThemeCSS bool
	AllowedOrigins  string
	CacheTTLSeconds int
	Status          string // "active" | "disabled"
	CreatedAt       string
	UpdatedAt       string
}

// EmbedInput holds validated/raw input for creating or updating an Embed.
type EmbedInput struct {
	Name            string
	Slug            string
	Template        string
	SourceType      string
	SourceConfig    SourceConfig
	StyleConfig     StyleConfig
	CustomCSS       string
	InheritThemeCSS bool
	AllowedOrigins  string
	CacheTTLSeconds int
	Status          string
}

// Service manages embed definitions in the database and coordinates cache invalidation.
type Service struct {
	db     *db.DB
	loader *Loader
	cache  *cache.Store
}

// NewService creates a new embed Service.
func NewService(database *db.DB, loader *Loader, cacheStore *cache.Store) *Service {
	return &Service{
		db:     database,
		loader: loader,
		cache:  cacheStore,
	}
}

var (
	embedSlugUnsafeRe = regexp.MustCompile(`[^a-z0-9-]+`)
	embedSlugMultiRe  = regexp.MustCompile(`-{2,}`)
	reservedSlugs     = map[string]bool{
		"typedock-embed":    true,
		"typedock-embed-js": true,
		"typedock-embed.js": true,
		"embed":             true,
		"embeds":            true,
		"assets":            true,
		"iframe":            true,
		"new":               true,
		"clear-cache":       true,
	}
)

// NormalizeSlug converts raw input into a safe URL slug for /embeds/{slug}/iframe.
func NormalizeSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, " ", "-")
	s = embedSlugUnsafeRe.ReplaceAllString(s, "-")
	s = embedSlugMultiRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 100 {
		s = strings.TrimRight(s[:100], "-")
	}
	return s
}

var originHostRe = regexp.MustCompile(`^(\*\.)?[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*(:[0-9]{1,5})?$`)

// ParseAllowedOrigins validates and normalizes user-supplied origin allowlists.
// Empty input defaults to "*". Multiple entries may be comma-, newline-, or space-separated.
// Returns the canonical stored string (e.g. "*" or "https://a.example.com, https://*.b.example.com").
func ParseAllowedOrigins(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "*" {
		return "*", nil
	}

	// Split on commas, newlines, tabs, or spaces.
	tokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	if len(tokens) == 0 {
		return "*", nil
	}

	seen := map[string]bool{}
	var out []string
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if tok == "*" {
			return "*", nil
		}
		if tok == "'self'" {
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
			continue
		}
		if strings.ContainsAny(tok, ";\"'<>\\") {
			return "", fmt.Errorf("invalid origin %q", tok)
		}
		// Trim optional trailing slash so "https://example.com/" works gracefully.
		tok = strings.TrimRight(tok, "/")
		u, err := url.Parse(tok)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("origin %q must be a valid http(s) origin (e.g. https://example.com)", tok)
		}
		if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("origin %q must not include a path, query, fragment, or credentials", tok)
		}
		host := strings.ToLower(u.Host)
		if !originHostRe.MatchString(host) {
			return "", fmt.Errorf("origin %q has an invalid host", tok)
		}
		canon := strings.ToLower(u.Scheme) + "://" + host
		if !seen[canon] {
			seen[canon] = true
			out = append(out, canon)
		}
	}
	if len(out) == 0 {
		return "*", nil
	}
	return strings.Join(out, ", "), nil
}

// FrameAncestorsDirective returns the CSP frame-ancestors value for an embed.
// When explicit origins are configured, 'self' is always included so the CMS admin preview works.
func FrameAncestorsDirective(allowedOrigins string) string {
	norm, err := ParseAllowedOrigins(allowedOrigins)
	if err != nil || norm == "" || norm == "*" {
		return "*"
	}
	parts := strings.Split(norm, ",")
	hasSelf := false
	var tokens []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == "'self'" {
			hasSelf = true
		}
		tokens = append(tokens, p)
	}
	if len(tokens) == 0 {
		return "*"
	}
	if !hasSelf {
		tokens = append([]string{"'self'"}, tokens...)
	}
	return strings.Join(tokens, " ")
}

// SanitizeCustomCSS prevents breaking out of the <style> block in iframe HTML.
// Removing all '<' characters guarantees that no HTML tag (e.g. </style> or <script>)
// or HTML comment opener (<!--) can exist or be re-formed across repeated passes.
func SanitizeCustomCSS(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ReplaceAll(s, "<", "")
	for strings.Contains(s, "-->") {
		s = strings.ReplaceAll(s, "-->", "")
	}
	return s
}

func (s *Service) normalizeInput(in EmbedInput) (EmbedInput, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return in, errors.New("name is required")
	}

	slug := NormalizeSlug(in.Slug)
	if slug == "" {
		slug = NormalizeSlug(in.Name)
	}
	if slug == "" {
		return in, errors.New("slug is required (use ASCII letters, numbers, and hyphens)")
	}
	if reservedSlugs[slug] {
		return in, fmt.Errorf("slug %q is reserved", slug)
	}
	in.Slug = slug

	in.Template = strings.TrimSpace(in.Template)
	if in.Template == "" {
		in.Template = "text-list"
	}
	if s.loader != nil {
		m, err := s.loader.Load(in.Template)
		if err != nil {
			return in, fmt.Errorf("invalid embed template %q: %w", in.Template, err)
		}
		in.SourceType = strings.TrimSpace(in.SourceType)
		if in.SourceType == "" {
			in.SourceType = "posts"
		}
		if !m.SupportsSource(in.SourceType) {
			return in, fmt.Errorf("template %q does not support source type %q", in.Template, in.SourceType)
		}
	} else {
		if in.SourceType != "posts" && in.SourceType != "pages" {
			in.SourceType = "posts"
		}
	}

	if in.SourceConfig.Count <= 0 {
		in.SourceConfig.Count = DefaultCount
	}
	if in.SourceConfig.Count > MaxCount {
		in.SourceConfig.Count = MaxCount
	}
	in.SourceConfig.CategorySlug = strings.TrimSpace(in.SourceConfig.CategorySlug)
	in.SourceConfig.TagSlug = strings.TrimSpace(in.SourceConfig.TagSlug)
	in.SourceConfig.ParentID = strings.TrimSpace(in.SourceConfig.ParentID)

	in.StyleConfig.AccentColor = strings.TrimSpace(in.StyleConfig.AccentColor)
	in.StyleConfig.TextColor = strings.TrimSpace(in.StyleConfig.TextColor)
	in.StyleConfig.MutedColor = strings.TrimSpace(in.StyleConfig.MutedColor)
	in.StyleConfig.BgColor = strings.TrimSpace(in.StyleConfig.BgColor)
	in.StyleConfig.CardBgColor = strings.TrimSpace(in.StyleConfig.CardBgColor)
	in.StyleConfig.BorderColor = strings.TrimSpace(in.StyleConfig.BorderColor)
	in.StyleConfig.BorderRadius = strings.TrimSpace(in.StyleConfig.BorderRadius)
	in.StyleConfig.FontFamily = strings.TrimSpace(in.StyleConfig.FontFamily)

	in.CustomCSS = SanitizeCustomCSS(in.CustomCSS)

	origins, err := ParseAllowedOrigins(in.AllowedOrigins)
	if err != nil {
		return in, err
	}
	in.AllowedOrigins = origins

	if in.CacheTTLSeconds < 0 {
		in.CacheTTLSeconds = DefaultCacheTTL
	}
	if in.CacheTTLSeconds > MaxCacheTTL {
		in.CacheTTLSeconds = MaxCacheTTL
	}

	if in.Status != "disabled" {
		in.Status = "active"
	}
	return in, nil
}

// Create validates and inserts a new Embed record.
func (s *Service) Create(in EmbedInput) (*Embed, error) {
	norm, err := s.normalizeInput(in)
	if err != nil {
		return nil, err
	}
	if existing, _ := s.GetBySlug(norm.Slug); existing != nil {
		return nil, fmt.Errorf("embed slug %q already exists", norm.Slug)
	}

	id := core.NewID()
	now := core.NowUTC()
	srcJSON, _ := json.Marshal(norm.SourceConfig)
	styleJSON, _ := json.Marshal(norm.StyleConfig)
	inheritInt := 0
	if norm.InheritThemeCSS {
		inheritInt = 1
	}

	_, err = s.db.Exec(`
		INSERT INTO embeds (
			id, name, slug, template, source_type, source_config, style_config,
			custom_css, inherit_theme_css, allowed_origins, cache_ttl_seconds,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, norm.Name, norm.Slug, norm.Template, norm.SourceType, string(srcJSON), string(styleJSON),
		norm.CustomCSS, inheritInt, norm.AllowedOrigins, norm.CacheTTLSeconds,
		norm.Status, now, now)
	if err != nil {
		return nil, err
	}
	s.ClearCache()
	return s.GetByID(id)
}

// Update validates and updates an existing Embed record.
func (s *Service) Update(id string, in EmbedInput) (*Embed, error) {
	existing, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, errors.New("embed not found")
	}

	norm, err := s.normalizeInput(in)
	if err != nil {
		return nil, err
	}
	if other, _ := s.GetBySlug(norm.Slug); other != nil && other.ID != id {
		return nil, fmt.Errorf("embed slug %q already exists", norm.Slug)
	}

	now := core.NowUTC()
	srcJSON, _ := json.Marshal(norm.SourceConfig)
	styleJSON, _ := json.Marshal(norm.StyleConfig)
	inheritInt := 0
	if norm.InheritThemeCSS {
		inheritInt = 1
	}

	_, err = s.db.Exec(`
		UPDATE embeds
		SET name = ?, slug = ?, template = ?, source_type = ?, source_config = ?, style_config = ?,
		    custom_css = ?, inherit_theme_css = ?, allowed_origins = ?, cache_ttl_seconds = ?,
		    status = ?, updated_at = ?
		WHERE id = ?
	`, norm.Name, norm.Slug, norm.Template, norm.SourceType, string(srcJSON), string(styleJSON),
		norm.CustomCSS, inheritInt, norm.AllowedOrigins, norm.CacheTTLSeconds,
		norm.Status, now, id)
	if err != nil {
		return nil, err
	}
	s.ClearCache()
	return s.GetByID(id)
}

// Delete removes an Embed record by ID.
func (s *Service) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM embeds WHERE id = ?`, id)
	if err == nil {
		s.ClearCache()
	}
	return err
}

// GetByID fetches a single Embed by ID.
func (s *Service) GetByID(id string) (*Embed, error) {
	row := s.db.QueryRow(selectEmbedSQL+` WHERE id = ? LIMIT 1`, id)
	e, err := scanEmbed(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// GetBySlug fetches a single Embed by slug.
func (s *Service) GetBySlug(slug string) (*Embed, error) {
	row := s.db.QueryRow(selectEmbedSQL+` WHERE slug = ? LIMIT 1`, slug)
	e, err := scanEmbed(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// List returns all configured Embeds ordered by creation date descending.
func (s *Service) List() ([]*Embed, error) {
	rows, err := s.db.Query(selectEmbedSQL + ` ORDER BY created_at DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Embed
	for rows.Next() {
		e, err := scanEmbed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ClearCache purges all rendered embed HTML from L1+L2 cache across all worker processes.
func (s *Service) ClearCache() {
	if s != nil && s.cache != nil {
		_ = s.cache.Clear(CacheNamespace)
	}
}

const selectEmbedSQL = `
	SELECT id, name, slug, template, source_type, source_config, style_config,
	       custom_css, inherit_theme_css, allowed_origins, cache_ttl_seconds,
	       status, created_at, updated_at
	FROM embeds
`

func scanEmbed(scanner interface{ Scan(dest ...any) error }) (*Embed, error) {
	var (
		e                                           Embed
		srcRaw, styleRaw, customCSS, allowedOrigins sql.NullString
		inheritInt                                  int
	)
	if err := scanner.Scan(
		&e.ID, &e.Name, &e.Slug, &e.Template, &e.SourceType,
		&srcRaw, &styleRaw, &customCSS, &inheritInt, &allowedOrigins,
		&e.CacheTTLSeconds, &e.Status, &e.CreatedAt, &e.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if srcRaw.Valid && strings.TrimSpace(srcRaw.String) != "" {
		_ = json.Unmarshal([]byte(srcRaw.String), &e.SourceConfig)
	}
	if e.SourceConfig.Count <= 0 {
		e.SourceConfig.Count = DefaultCount
	}
	if styleRaw.Valid && strings.TrimSpace(styleRaw.String) != "" {
		_ = json.Unmarshal([]byte(styleRaw.String), &e.StyleConfig)
	}
	if customCSS.Valid {
		e.CustomCSS = customCSS.String
	}
	e.InheritThemeCSS = inheritInt != 0
	if allowedOrigins.Valid && strings.TrimSpace(allowedOrigins.String) != "" {
		e.AllowedOrigins = allowedOrigins.String
	} else {
		e.AllowedOrigins = "*"
	}
	if e.Status == "" {
		e.Status = "active"
	}
	return &e, nil
}

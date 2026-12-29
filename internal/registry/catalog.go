package registry

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
)

const (
	// CatalogSchemaVersion is the required schema version for signed registry catalogs.
	// Unverified v1 preview catalogs are explicitly rejected.
	CatalogSchemaVersion = 2

	// ExpectedSignatureSubject identifies the signed catalog payload type.
	ExpectedSignatureSubject = "catalog.json"

	// DefaultRegistryBaseURL is the canonical HTTPS base URL for the official registry.
	DefaultRegistryBaseURL = "https://registry.typedock.com/v2"

	// DefaultCatalogCacheTTL is the in-memory browse/search cache duration for verified catalogs.
	DefaultCatalogCacheTTL = 15 * time.Minute

	// MaxCatalogBytes bounds the maximum catalog.json response size.
	MaxCatalogBytes int64 = 4 << 20 // 4 MiB

	// MaxSignatureBytes bounds the maximum catalog.json.sig response size.
	MaxSignatureBytes int64 = 64 << 10 // 64 KiB
)

// CatalogV2 is the signed v2 plugin catalog schema fetched from the registry.
type CatalogV2 struct {
	SchemaVersion    int             `json:"schema_version"`
	RegistryID       string          `json:"registry_id"`
	Generation       uint64          `json:"generation"`
	IssuedAt         string          `json:"issued_at"`
	ExpiresAt        string          `json:"expires_at"`
	SignatureSubject string          `json:"signature_subject"`
	Plugins          []CatalogPlugin `json:"plugins"`
}

// LocalizedMeta holds plain-text localized catalog copy (escaped when rendered in HTML).
type LocalizedMeta struct {
	Name        string `json:"name"`
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`
}

// RevocationInfo records why a specific plugin release version was revoked.
type RevocationInfo struct {
	Reason            string `json:"reason"`
	RecommendedAction string `json:"recommended_action,omitempty"`
	RevokedAt         string `json:"revoked_at,omitempty"`
}

// CatalogPlugin describes one official plugin entry and its published versions.
type CatalogPlugin struct {
	Slug          string                    `json:"slug"`
	DefaultLocale string                    `json:"default_locale,omitempty"`
	Translations  map[string]LocalizedMeta  `json:"translations"`
	Author        string                    `json:"author"`
	Homepage      string                    `json:"homepage,omitempty"`
	Tags          []string                  `json:"tags,omitempty"`
	Disclosures   plugin.Disclosures        `json:"disclosures"`
	Releases      []CatalogRelease          `json:"releases"`
	Revoked       map[string]RevocationInfo `json:"revoked,omitempty"`
}

// CatalogRelease describes a single signed, verifiable ZIP release for a plugin.
type CatalogRelease struct {
	Version            string              `json:"version"`
	MinTypeDockVersion string              `json:"min_typedock_version,omitempty"`
	TestedUpTo         string              `json:"tested_up_to,omitempty"`
	DownloadPath       string              `json:"download_path"`
	SHA256             string              `json:"sha256"`
	Size               int64               `json:"size"`
	PublishedAt        string              `json:"published_at,omitempty"`
	Disclosures        *plugin.Disclosures `json:"disclosures,omitempty"`
}

// EffectiveDisclosures returns the release-specific disclosures when present,
// falling back to the plugin-level disclosures.
func (p *CatalogPlugin) EffectiveDisclosures(rel *CatalogRelease) plugin.Disclosures {
	if rel != nil && rel.Disclosures != nil {
		return *rel.Disclosures
	}
	if p != nil {
		return p.Disclosures
	}
	return plugin.Disclosures{}
}

// Localized selects the display strings in priority order:
// 1. exact admin locale, 2. primary language subtag, 3. plugin default locale,
// 4. English ("en"), 5. first available sorted translation key, 6. slug fallback.
func (p *CatalogPlugin) Localized(locale string) LocalizedMeta {
	if p == nil {
		return LocalizedMeta{}
	}
	candidates := make([]string, 0, 4)
	addCand := func(raw string) {
		norm := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "_", "-")))
		if norm == "" {
			return
		}
		candidates = append(candidates, norm)
		if idx := strings.Index(norm, "-"); idx > 0 {
			candidates = append(candidates, norm[:idx])
		}
	}
	addCand(locale)
	addCand(p.DefaultLocale)
	addCand("en")

	// Normalize translation map keys for case-insensitive lookup.
	byLower := make(map[string]LocalizedMeta, len(p.Translations))
	keys := make([]string, 0, len(p.Translations))
	for k, v := range p.Translations {
		lk := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(k, "_", "-")))
		if lk != "" {
			byLower[lk] = v
			keys = append(keys, lk)
		}
	}
	for _, c := range candidates {
		if meta, ok := byLower[c]; ok && (strings.TrimSpace(meta.Name) != "" || strings.TrimSpace(meta.Summary) != "") {
			if strings.TrimSpace(meta.Name) == "" {
				meta.Name = p.Slug
			}
			return meta
		}
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		meta := byLower[keys[0]]
		if strings.TrimSpace(meta.Name) == "" {
			meta.Name = p.Slug
		}
		return meta
	}
	return LocalizedMeta{Name: p.Slug}
}

// RevocationFor returns revocation details if version is revoked.
func (p *CatalogPlugin) RevocationFor(version string) (RevocationInfo, bool) {
	if p == nil || len(p.Revoked) == 0 {
		return RevocationInfo{}, false
	}
	norm := core.NormalizeSemverString(version)
	if info, ok := p.Revoked[norm]; ok {
		return info, true
	}
	if info, ok := p.Revoked[version]; ok {
		return info, true
	}
	return RevocationInfo{}, false
}

// LatestCompatibleRelease selects the highest numeric MAJOR.MINOR.PATCH stable release
// that is not revoked and satisfies min_typedock_version against currentTypeDockVersion.
func (p *CatalogPlugin) LatestCompatibleRelease(currentTypeDockVersion string) (*CatalogRelease, bool) {
	if p == nil {
		return nil, false
	}
	var best *CatalogRelease
	for i := range p.Releases {
		rel := &p.Releases[i]
		if !core.IsExactStableSemver(rel.Version) {
			continue
		}
		if _, revoked := p.RevocationFor(rel.Version); revoked {
			continue
		}
		if rel.MinTypeDockVersion != "" {
			ok, err := core.SatisfiesMinVersion(currentTypeDockVersion, rel.MinTypeDockVersion)
			if err != nil || !ok {
				continue
			}
		}
		if best == nil {
			best = rel
			continue
		}
		if cmp, ok := core.CompareSemver(rel.Version, best.Version); ok && cmp > 0 {
			best = rel
		}
	}
	return best, best != nil
}

// FindRelease looks up an exact version in the plugin's release list and reports
// whether that version is revoked.
func (p *CatalogPlugin) FindRelease(version string) (*CatalogRelease, *RevocationInfo, bool) {
	if p == nil {
		return nil, nil, false
	}
	norm := core.NormalizeSemverString(version)
	var rev *RevocationInfo
	if info, ok := p.RevocationFor(norm); ok {
		cp := info
		rev = &cp
	}
	for i := range p.Releases {
		if core.NormalizeSemverString(p.Releases[i].Version) == norm {
			rel := p.Releases[i]
			return &rel, rev, true
		}
	}
	return nil, rev, false
}

// PluginBySlug finds a plugin entry in the catalog by exact slug.
func (c *CatalogV2) PluginBySlug(slug string) (*CatalogPlugin, bool) {
	if c == nil {
		return nil, false
	}
	slug = strings.TrimSpace(slug)
	for i := range c.Plugins {
		if c.Plugins[i].Slug == slug {
			return &c.Plugins[i], true
		}
	}
	return nil, false
}

// Search filters plugins locally (never sending queries to the registry) by case-insensitive
// substring matching against localized name, summary, description, slug, and tags.
func (c *CatalogV2) Search(query, locale string) []CatalogPlugin {
	if c == nil {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]CatalogPlugin, 0, len(c.Plugins))
	for _, p := range c.Plugins {
		if q == "" || matchesPluginQuery(&p, q, locale) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

func matchesPluginQuery(p *CatalogPlugin, q, locale string) bool {
	if strings.Contains(strings.ToLower(p.Slug), q) {
		return true
	}
	loc := p.Localized(locale)
	if strings.Contains(strings.ToLower(loc.Name), q) ||
		strings.Contains(strings.ToLower(loc.Summary), q) ||
		strings.Contains(strings.ToLower(loc.Description), q) {
		return true
	}
	for _, tr := range p.Translations {
		if strings.Contains(strings.ToLower(tr.Name), q) ||
			strings.Contains(strings.ToLower(tr.Summary), q) {
			return true
		}
	}
	for _, tag := range p.Tags {
		if strings.Contains(strings.ToLower(tag), q) {
			return true
		}
	}
	return false
}

// Validate checks structural integrity, schema v2 requirement, freshness bounds,
// unique slugs, strict download paths, and SHA-256/size constraints.
func (c *CatalogV2) Validate(now time.Time) (issuedAt time.Time, expiresAt time.Time, err error) {
	if c == nil {
		return time.Time{}, time.Time{}, errors.New("catalog is nil")
	}
	if c.SchemaVersion != CatalogSchemaVersion {
		return time.Time{}, time.Time{}, fmt.Errorf("unsupported registry catalog schema_version %d (expected %d)", c.SchemaVersion, CatalogSchemaVersion)
	}
	if strings.TrimSpace(c.RegistryID) == "" {
		return time.Time{}, time.Time{}, errors.New("catalog missing registry_id")
	}
	if c.Generation == 0 {
		return time.Time{}, time.Time{}, errors.New("catalog generation must be >= 1")
	}
	if strings.TrimSpace(c.SignatureSubject) != ExpectedSignatureSubject {
		return time.Time{}, time.Time{}, fmt.Errorf("unexpected catalog signature_subject %q (expected %q)", c.SignatureSubject, ExpectedSignatureSubject)
	}
	issuedAt, err = time.Parse(time.RFC3339, strings.TrimSpace(c.IssuedAt))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid catalog issued_at: %w", err)
	}
	expiresAt, err = time.Parse(time.RFC3339, strings.TrimSpace(c.ExpiresAt))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid catalog expires_at: %w", err)
	}
	if !expiresAt.After(issuedAt) {
		return time.Time{}, time.Time{}, errors.New("catalog expires_at must be after issued_at")
	}
	if now.After(expiresAt) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: expired at %s", ErrCatalogExpired, expiresAt.UTC().Format(time.RFC3339))
	}
	if issuedAt.After(now.Add(5 * time.Minute)) {
		return time.Time{}, time.Time{}, fmt.Errorf("catalog issued_at %s is in the future", issuedAt.UTC().Format(time.RFC3339))
	}

	seenSlugs := make(map[string]struct{}, len(c.Plugins))
	for i, p := range c.Plugins {
		if err := pkgstore.ValidateSlug(p.Slug); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("catalog plugins[%d]: %w", i, err)
		}
		if _, dup := seenSlugs[p.Slug]; dup {
			return time.Time{}, time.Time{}, fmt.Errorf("duplicate plugin slug %q in catalog", p.Slug)
		}
		seenSlugs[p.Slug] = struct{}{}

		seenVers := make(map[string]struct{}, len(p.Releases))
		for j, rel := range p.Releases {
			if !core.IsExactStableSemver(rel.Version) {
				return time.Time{}, time.Time{}, fmt.Errorf("plugin %q releases[%d]: invalid stable semver %q", p.Slug, j, rel.Version)
			}
			if _, dup := seenVers[rel.Version]; dup {
				return time.Time{}, time.Time{}, fmt.Errorf("plugin %q has duplicate release version %q", p.Slug, rel.Version)
			}
			seenVers[rel.Version] = struct{}{}
			if err := ValidateDownloadPath(rel.DownloadPath, p.Slug); err != nil {
				return time.Time{}, time.Time{}, fmt.Errorf("plugin %q version %s: %w", p.Slug, rel.Version, err)
			}
			if err := validateSHA256Hex(rel.SHA256); err != nil {
				return time.Time{}, time.Time{}, fmt.Errorf("plugin %q version %s: %w", p.Slug, rel.Version, err)
			}
			if rel.Size <= 0 || rel.Size > pkgstore.MaxZipBytes {
				return time.Time{}, time.Time{}, fmt.Errorf("plugin %q version %s: invalid zip size %d", p.Slug, rel.Version, rel.Size)
			}
		}
	}
	return issuedAt, expiresAt, nil
}

// ValidateDownloadPath ensures a catalog release download_path is strictly relative to the
// fixed registry base URL under packages/plugins/<slug>/*.zip with no traversal or URL schemes.
func ValidateDownloadPath(rawPath, slug string) error {
	s := strings.TrimSpace(rawPath)
	if s == "" {
		return errors.New("empty download_path")
	}
	if strings.ContainsAny(s, "\\\x00\r\n?#") || strings.Contains(s, "://") || strings.HasPrefix(s, "/") {
		return fmt.Errorf("disallowed download_path %q", rawPath)
	}
	clean := path.Clean(s)
	if clean != s || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return fmt.Errorf("non-canonical download_path %q", rawPath)
	}
	wantPrefix := "packages/plugins/" + slug + "/"
	if !strings.HasPrefix(clean, wantPrefix) || !strings.HasSuffix(strings.ToLower(clean), ".zip") {
		return fmt.Errorf("download_path %q must reside under %s*.zip", rawPath, wantPrefix)
	}
	return nil
}

func validateSHA256Hex(s string) error {
	s = strings.TrimSpace(s)
	if len(s) != 64 {
		return fmt.Errorf("invalid sha256 length %d", len(s))
	}
	if s != strings.ToLower(s) {
		return errors.New("sha256 must be lowercase hex")
	}
	if _, err := hex.DecodeString(s); err != nil {
		return fmt.Errorf("invalid sha256 hex: %w", err)
	}
	return nil
}

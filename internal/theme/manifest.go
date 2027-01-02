package theme

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flosch/pongo2/v6"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
)

// SupportedThemeAPIVersion is the theme manifest API version supported by this binary.
const SupportedThemeAPIVersion = 1

// Manifest models TypeDock's themes/<slug>/theme.json.
type Manifest struct {
	Slug             string                  `json:"-"`
	Dir              string                  `json:"-"`
	HasPreview       bool                    `json:"-"`
	PreviewFile      string                  `json:"-"`
	PreviewURL       string                  `json:"-"`
	ContentHash      string                  `json:"-"`
	IsOverride       bool                    `json:"-"`
	HasBundled       bool                    `json:"-"`
	HasPrevious      bool                    `json:"-"`
	Name             string                  `json:"name"`
	Version          string                  `json:"version"`
	APIVersion       int                     `json:"api_version,omitempty"`
	RequiresTypeDock string                  `json:"requires_typedock,omitempty"`
	Description      string                  `json:"description"`
	Author           string                  `json:"author"`
	Settings         map[string]SettingGroup `json:"settings"`
	Menus            map[string]MenuDef      `json:"menus"`
	Slots            map[string]SlotDef      `json:"slots"`
	Templates        map[string]string       `json:"templates"`
}

type SettingGroup struct {
	Label  string                  `json:"label"`
	Fields map[string]SettingField `json:"fields"`
}

type SettingField struct {
	Type    string            `json:"type"` // color | select | boolean | text | textarea | image | number
	Label   string            `json:"label"`
	Hint    string            `json:"hint"`
	Options map[string]string `json:"options"`
	Default any               `json:"default"`
}

type MenuDef struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type SlotDef struct {
	Label    string        `json:"label"`
	Context  []string      `json:"context"`
	Defaults []SlotDefault `json:"defaults"`
}

type SlotDefault struct {
	Component string         `json:"component"`
	Params    map[string]any `json:"params"`
}

type cachedManifest struct {
	manifest    *Manifest
	modTime     time.Time
	dir         string
	contentHash string
}

// Loader discovers and activates themes on disk (and stateless DB releases) with caching.
type Loader struct {
	ThemesDir    string
	Site         *content.SiteService
	Slots        *component.SlotService
	PkgStore     *pkgstore.Store
	MediaBaseURL string

	mu            sync.RWMutex
	manifestCache map[string]cachedManifest
}

func NewLoader(themesDir string, site *content.SiteService, slots *component.SlotService) *Loader {
	return &Loader{
		ThemesDir:     themesDir,
		Site:          site,
		Slots:         slots,
		manifestCache: make(map[string]cachedManifest),
	}
}

// InvalidateCache clears the cached theme manifests.
func (l *Loader) InvalidateCache() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.manifestCache = make(map[string]cachedManifest)
	l.mu.Unlock()
}

func (l *Loader) hasBundled(slug string) bool {
	_, err := os.Stat(filepath.Join(l.ThemesDir, slug, "theme.json"))
	return err == nil
}

// Load reads a single theme's theme.json (preferring active stateless release when configured).
func (l *Loader) Load(slug string) (*Manifest, error) {
	if slug == "" || slug == "." || slug == ".." || filepath.Base(slug) != slug {
		return nil, fmt.Errorf("invalid theme slug %q", slug)
	}

	dir := filepath.Join(l.ThemesDir, slug)
	var rel *pkgstore.Release
	if l.PkgStore != nil {
		extractedDir, activeRel, err := l.PkgStore.EnsureExtracted(context.Background(), pkgstore.KindTheme, slug)
		if err != nil {
			// Fail loudly rather than silently falling back to bundled theme when DB override fails to restore.
			return nil, fmt.Errorf("restore theme %q: %w", slug, err)
		}
		if activeRel != nil && extractedDir != "" {
			dir = extractedDir
			rel = activeRel
		}
	}

	manifestPath := filepath.Join(dir, "theme.json")
	fi, err := os.Stat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read theme.json for %q: %w", slug, err)
	}
	modTime := fi.ModTime()
	contentHash := ""
	if rel != nil {
		contentHash = rel.ContentHash
	}

	l.mu.RLock()
	if entry, ok := l.manifestCache[slug]; ok && entry.dir == dir && entry.contentHash == contentHash && entry.modTime.Equal(modTime) {
		l.mu.RUnlock()
		return entry.manifest, nil
	}
	l.mu.RUnlock()

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read theme.json for %q: %w", slug, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse theme.json for %q: %w", slug, err)
	}
	m.Slug = slug
	m.Dir = dir
	m.ContentHash = contentHash
	m.IsOverride = rel != nil
	m.HasBundled = l.hasBundled(slug)
	if l.PkgStore != nil {
		m.HasPrevious = l.PkgStore.HasPrevious(context.Background(), pkgstore.KindTheme, slug)
	}
	if m.Name == "" {
		m.Name = slug
	}
	if err := m.ValidateCompatibility(slug); err != nil {
		return nil, err
	}
	if rel != nil && rel.Manifest != nil && rel.Manifest.PreviewAsset != "" {
		m.HasPreview = true
		m.PreviewFile = rel.Manifest.PreviewAsset
		m.PreviewURL = core.MediaPublicURL(l.MediaBaseURL, "", pkgstore.PublicAssetURLPath(pkgstore.KindTheme, slug, rel.ContentHash, rel.Manifest.PreviewAsset))
	} else {
		for _, candidate := range []string{"assets/screenshot.svg", "assets/screenshot.png", "screenshot.png", "screenshot.svg"} {
			if _, err := os.Stat(filepath.Join(dir, candidate)); err == nil {
				m.HasPreview = true
				m.PreviewFile = candidate
				m.PreviewURL = "/themes/" + slug + "/" + candidate
				break
			}
		}
	}

	l.mu.Lock()
	if l.manifestCache == nil {
		l.manifestCache = make(map[string]cachedManifest)
	}
	l.manifestCache[slug] = cachedManifest{
		manifest:    &m,
		modTime:     modTime,
		dir:         dir,
		contentHash: contentHash,
	}
	l.mu.Unlock()

	return &m, nil
}

// List discovers all valid themes (combining bundled ThemesDir and active stateless DB releases)
// sorted by slug ("default" first).
func (l *Loader) List() ([]*Manifest, error) {
	slugSet := map[string]bool{}
	if entries, err := os.ReadDir(l.ThemesDir); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				slugSet[e.Name()] = true
			}
		}
	} else if l.PkgStore == nil {
		return nil, err
	}
	if l.PkgStore != nil {
		if active, err := l.PkgStore.ListActive(context.Background(), pkgstore.KindTheme); err == nil {
			for _, rel := range active {
				slugSet[rel.Slug] = true
			}
		}
	}

	var out []*Manifest
	for slug := range slugSet {
		m, err := l.Load(slug)
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Slug == "default" {
			return true
		}
		if out[j].Slug == "default" {
			return false
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

// InstallZip validates a theme ZIP archive (manifest + Pongo2 template syntax) and installs or replaces it.
// Works in both stateless mode (3-tier storage with rollback) and traditional mode (atomic filesystem install).
func (l *Loader) InstallZip(rawZip []byte, explicitSlug string, replaceOnly bool, createdBy string) (*Manifest, []string, error) {
	files, suggestedSlug, err := pkgstore.ExtractSafeZip(bytes.NewReader(rawZip), int64(len(rawZip)), "theme.json")
	if err != nil {
		return nil, nil, err
	}

	slug := strings.TrimSpace(explicitSlug)
	if replaceOnly {
		if slug == "" {
			return nil, nil, fmt.Errorf("target theme slug is required for replacement")
		}
		if suggestedSlug != "" && suggestedSlug != slug {
			return nil, nil, fmt.Errorf("archive top-level directory %q does not match target theme slug %q", suggestedSlug, slug)
		}
	} else if slug == "" {
		slug = suggestedSlug
	}
	if err := pkgstore.ValidateSlug(slug); err != nil {
		return nil, nil, fmt.Errorf("theme slug is required (use a single top-level directory in the ZIP or specify a slug): %w", err)
	}

	var parsed Manifest
	if err := json.Unmarshal(files["theme.json"], &parsed); err != nil {
		return nil, nil, fmt.Errorf("invalid theme.json: %w", err)
	}
	if strings.TrimSpace(parsed.Name) == "" {
		parsed.Name = slug
	}

	// Check existing slug conflict for "add new" vs "replace".
	existing, existErr := l.Load(slug)
	if !replaceOnly && existErr == nil && existing != nil {
		return nil, nil, fmt.Errorf("theme %q already exists; use Replace to update it", slug)
	}

	// Validate template syntax in an isolated temp directory with fallback to default theme.
	if err := l.validateThemeTemplates(slug, files); err != nil {
		return nil, nil, err
	}

	var warnings []string
	if existing != nil {
		for slotKey := range existing.Slots {
			if _, ok := parsed.Slots[slotKey]; !ok {
				warnings = append(warnings, fmt.Sprintf("slot %q defined in previous theme version is absent in the new theme", slotKey))
			}
		}
	}

	if err := parsed.ValidateCompatibility(slug); err != nil {
		return nil, nil, err
	}

	if l.PkgStore != nil {
		if _, err := l.PkgStore.Publish(context.Background(), pkgstore.PublishInput{
			Kind:      pkgstore.KindTheme,
			Slug:      slug,
			Version:   parsed.Version,
			SourceZip: rawZip,
			Files:     files,
			CreatedBy: createdBy,
		}); err != nil {
			return nil, nil, err
		}
		l.InvalidateCache()
		if l.Site != nil {
			l.Site.BumpSyncGen("packages")
		}
	} else {
		if err := pkgstore.InstallToFilesystemAtomic(files, l.ThemesDir, slug); err != nil {
			return nil, nil, err
		}
		l.InvalidateCache()
	}

	installed, err := l.Load(slug)
	if err != nil {
		return nil, warnings, err
	}
	return installed, warnings, nil
}

// ValidateCompatibility verifies that the theme manifest targets a supported API version
// and is compatible with the running TypeDock binary version.
func (m *Manifest) ValidateCompatibility(slug string) error {
	if m == nil {
		return fmt.Errorf("theme %q manifest is nil", slug)
	}
	if m.APIVersion == 0 {
		m.APIVersion = SupportedThemeAPIVersion
	}
	if m.APIVersion != SupportedThemeAPIVersion {
		return fmt.Errorf("theme %q requires unsupported api_version %d (supported: %d)", slug, m.APIVersion, SupportedThemeAPIVersion)
	}
	if m.RequiresTypeDock != "" {
		ok, err := core.SatisfiesMinVersion(core.Version, m.RequiresTypeDock)
		if err != nil {
			return fmt.Errorf("theme %q has invalid requires_typedock %q: %w", slug, m.RequiresTypeDock, err)
		}
		if !ok {
			return fmt.Errorf("theme %q requires TypeDock %s (running %s)", slug, m.RequiresTypeDock, core.Version)
		}
	}
	return nil
}

func (l *Loader) validateThemeTemplates(slug string, files map[string][]byte) error {
	stageDir, err := os.MkdirTemp("", "td-theme-val-*")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(stageDir); rmErr != nil {
			slog.Debug("remove theme validation stage dir failed", "dir", stageDir, "err", rmErr)
		}
	}()

	var layoutFiles []string
	for rel, data := range files {
		if !strings.HasPrefix(rel, "layouts/") &&
			!strings.HasPrefix(rel, "partials/") &&
			!strings.HasPrefix(rel, "components/") &&
			rel != "theme.json" {
			continue
		}
		dest := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(dest, data, 0o600); err != nil {
			return err
		}
		if strings.HasPrefix(rel, "layouts/") && strings.HasSuffix(rel, ".html") {
			layoutFiles = append(layoutFiles, rel)
		}
	}
	sort.Strings(layoutFiles)
	defaultDir := filepath.Join(l.ThemesDir, "default")
	if dm, err := l.Load("default"); err == nil && dm != nil && dm.Dir != "" {
		defaultDir = dm.Dir
	}
	for _, rel := range layoutFiles {
		fl := &fallbackLoader{activeDir: stageDir, defaultDir: defaultDir}
		absPath := fl.resolveRel(rel)
		if absPath == "" {
			continue
		}
		ts := pongo2.NewSet("validate:"+slug, fl)
		if _, err := ts.FromFile(absPath); err != nil {
			return fmt.Errorf("template validation failed for %s: %w", rel, err)
		}
	}
	return nil
}

// Rollback reverts a pkgstore theme to its previous stored release.
func (l *Loader) Rollback(slug string) (*Manifest, error) {
	if l.PkgStore == nil {
		return nil, fmt.Errorf("release rollback is only available in managed and stateless modes")
	}
	if _, err := l.PkgStore.RollbackToPrevious(context.Background(), pkgstore.KindTheme, slug); err != nil {
		return nil, err
	}
	l.InvalidateCache()
	if l.Site != nil {
		l.Site.BumpSyncGen("packages")
	}
	return l.Load(slug)
}

// RestoreBundled deactivates pkgstore DB overrides for slug so the image-bundled theme is used.
func (l *Loader) RestoreBundled(slug string) (*Manifest, error) {
	if l.PkgStore == nil {
		return nil, fmt.Errorf("bundled restore is only available in managed and stateless modes")
	}
	if !l.hasBundled(slug) {
		return nil, fmt.Errorf("theme %q has no bundled image version to restore", slug)
	}
	if err := l.PkgStore.RestoreBundled(context.Background(), pkgstore.KindTheme, slug); err != nil {
		return nil, err
	}
	l.InvalidateCache()
	if l.Site != nil {
		l.Site.BumpSyncGen("packages")
	}
	return l.Load(slug)
}

// retiredBundledThemes lists themes previously shipped in the core image that
// have been moved out to the official registry. Existing sites still configured
// for one of these without a separately installed package fall back to "default"
// instead of failing readiness checks after an upgrade.
var retiredBundledThemes = map[string]bool{
	"kinari": true,
}

func (l *Loader) canFallbackRetiredBundledTheme(slug string) bool {
	if !retiredBundledThemes[slug] {
		return false
	}
	if l.PkgStore != nil {
		activeRel, relErr := l.PkgStore.GetActive(context.Background(), pkgstore.KindTheme, slug)
		if relErr != nil || activeRel != nil {
			// Fail closed on DB read errors or when a user-installed package exists but failed to restore.
			return false
		}
	}
	return true
}

// LoadActiveStrict loads the configured active theme without falling back to "default",
// except for retired bundled themes when no separately installed package exists.
// Stateless readiness checks use this so missing or broken configured themes return 503.
func (l *Loader) LoadActiveStrict() (*Manifest, error) {
	slug := "default"
	if l.Site != nil {
		if s := strings.TrimSpace(l.Site.Info().ActiveTheme); s != "" {
			slug = s
		}
	}
	m, err := l.Load(slug)
	if err != nil && l.canFallbackRetiredBundledTheme(slug) {
		return l.Load("default")
	}
	return m, err
}

// Active returns the currently active theme manifest (falling back to "default" only if not a stateless restore error).
func (l *Loader) Active() (*Manifest, error) {
	slug := "default"
	if l.Site != nil {
		slug = l.Site.Info().ActiveTheme
	}
	m, err := l.Load(slug)
	if err != nil && slug != "default" {
		if l.PkgStore != nil {
			activeRel, relErr := l.PkgStore.GetActive(context.Background(), pkgstore.KindTheme, slug)
			if relErr != nil || activeRel != nil {
				// Never silently fall back to bundled default when an active stateless release failed to restore or DB read failed.
				return nil, err
			}
		}
		return l.Load("default")
	}
	return m, err
}

// Activate switches the active theme in site_options and seeds missing default slots from theme.json.
func (l *Loader) Activate(slug string, resetSlots bool) (*Manifest, error) {
	m, err := l.Load(slug)
	if err != nil {
		return nil, err
	}
	if l.Site != nil {
		if err := l.Site.Set("theme.active", slug, "theme"); err != nil {
			return nil, err
		}
	}
	if l.Slots != nil {
		for slotName, slotDef := range m.Slots {
			if resetSlots {
				_ = l.Slots.ClearSlot(slotName)
			}
			existing, _ := l.Slots.ListBySlot(slotName)
			if len(existing) == 0 && len(slotDef.Defaults) > 0 {
				for i, def := range slotDef.Defaults {
					_, _ = l.Slots.Add(slotName, def.Component, def.Params, i, component.SlotConditions{})
				}
			}
		}
	}
	return m, nil
}

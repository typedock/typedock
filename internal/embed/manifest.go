package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flosch/pongo2/v6"

	"github.com/typedock/typedock/internal/pkgstore"
)

// Manifest models embeds/<slug>/embed.json.
type Manifest struct {
	Slug        string         `json:"-"`
	Dir         string         `json:"-"`
	ContentHash string         `json:"-"`
	IsOverride  bool           `json:"-"`
	HasBundled  bool           `json:"-"`
	HasPrevious bool           `json:"-"`
	Name        string         `json:"name"`
	Version     string         `json:"version"`
	Description string         `json:"description"`
	Author      string         `json:"author"`
	SourceTypes []string       `json:"source_types"`
	Settings    map[string]any `json:"settings,omitempty"`
}

// SupportsSource reports whether this template declares support for sourceType.
// When SourceTypes is omitted, posts and pages are accepted by default.
func (m *Manifest) SupportsSource(sourceType string) bool {
	if m == nil {
		return false
	}
	if len(m.SourceTypes) == 0 {
		return sourceType == "posts" || sourceType == "pages"
	}
	for _, st := range m.SourceTypes {
		if st == sourceType || (st == "items" && (sourceType == "posts" || sourceType == "pages")) {
			return true
		}
	}
	return false
}

type cachedManifest struct {
	manifest    *Manifest
	modTime     time.Time
	dir         string
	contentHash string
}

// Loader discovers embed templates in EmbedsDir (and stateless DB releases) with caching.
type Loader struct {
	EmbedsDir string
	PkgStore  *pkgstore.Store

	mu            sync.RWMutex
	manifestCache map[string]cachedManifest
}

// NewLoader creates an embed template Loader rooted at embedsDir.
func NewLoader(embedsDir string) *Loader {
	return &Loader{
		EmbedsDir:     embedsDir,
		manifestCache: make(map[string]cachedManifest),
	}
}

// InvalidateCache clears cached embed template manifests.
func (l *Loader) InvalidateCache() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.manifestCache = make(map[string]cachedManifest)
	l.mu.Unlock()
}

func (l *Loader) hasBundled(slug string) bool {
	_, err1 := os.Stat(filepath.Join(l.EmbedsDir, slug, "embed.json"))
	_, err2 := os.Stat(filepath.Join(l.EmbedsDir, slug, "template.html"))
	return err1 == nil && err2 == nil
}

func isValidTemplateSlug(slug string) bool {
	if slug == "" || slug == "." || slug == ".." || filepath.Base(slug) != slug {
		return false
	}
	if strings.ContainsAny(slug, `/\`) {
		return false
	}
	return true
}

// Load reads embeds/<slug>/embed.json (preferring active stateless release when configured) and verifies template.html exists.
func (l *Loader) Load(slug string) (*Manifest, error) {
	if !isValidTemplateSlug(slug) {
		return nil, fmt.Errorf("invalid embed template slug %q", slug)
	}
	dir := filepath.Join(l.EmbedsDir, slug)
	var rel *pkgstore.Release
	if l.PkgStore != nil {
		extractedDir, activeRel, err := l.PkgStore.EnsureExtracted(context.Background(), pkgstore.KindEmbed, slug)
		if err != nil {
			return nil, fmt.Errorf("restore stateless embed template %q: %w", slug, err)
		}
		if activeRel != nil && extractedDir != "" {
			dir = extractedDir
			rel = activeRel
		}
	}

	manifestPath := filepath.Join(dir, "embed.json")
	tplPath := filepath.Join(dir, "template.html")

	if _, err := os.Stat(tplPath); err != nil {
		return nil, fmt.Errorf("missing template.html for embed template %q: %w", slug, err)
	}

	fi, err := os.Stat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read embed.json for %q: %w", slug, err)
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
		return nil, fmt.Errorf("read embed.json for %q: %w", slug, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse embed.json for %q: %w", slug, err)
	}
	m.Slug = slug
	m.Dir = dir
	m.ContentHash = contentHash
	m.IsOverride = rel != nil
	m.HasBundled = l.hasBundled(slug)
	if l.PkgStore != nil {
		m.HasPrevious = l.PkgStore.HasPrevious(context.Background(), pkgstore.KindEmbed, slug)
	}
	if strings.TrimSpace(m.Name) == "" {
		m.Name = slug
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

// List discovers all valid embed templates (bundled + stateless DB releases) sorted by slug.
func (l *Loader) List() ([]*Manifest, error) {
	slugSet := map[string]bool{}
	if entries, err := os.ReadDir(l.EmbedsDir); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				slugSet[e.Name()] = true
			}
		}
	} else if !os.IsNotExist(err) && l.PkgStore == nil {
		return nil, err
	}
	if l.PkgStore != nil {
		if active, err := l.PkgStore.ListActive(context.Background(), pkgstore.KindEmbed); err == nil {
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
	priority := func(slug string) int {
		switch slug {
		case "text-list":
			return 0
		case "card-grid":
			return 1
		default:
			return 2
		}
	}
	sort.Slice(out, func(i, j int) bool {
		pi, pj := priority(out[i].Slug), priority(out[j].Slug)
		if pi != pj {
			return pi < pj
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

// ReadStyleCSS reads style.css from the resolved template directory if present.
func (l *Loader) ReadStyleCSS(slug string) string {
	m, err := l.Load(slug)
	if err != nil || m == nil || m.Dir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(m.Dir, "style.css"))
	if err != nil {
		return ""
	}
	return string(raw)
}

// InstallZip validates an embed template ZIP (embed.json, template.html Pongo2 syntax, and
// source_types compatibility with existing embeds) and installs or replaces it.
func (l *Loader) InstallZip(rawZip []byte, explicitSlug string, replaceOnly bool, createdBy string, existingEmbeds []*Embed) (*Manifest, error) {
	files, suggestedSlug, err := pkgstore.ExtractSafeZip(bytes.NewReader(rawZip), int64(len(rawZip)), "embed.json")
	if err != nil {
		return nil, err
	}
	if _, ok := files["template.html"]; !ok {
		return nil, fmt.Errorf("template.html is required in embed template ZIP")
	}

	slug := strings.TrimSpace(explicitSlug)
	if replaceOnly {
		if slug == "" {
			return nil, fmt.Errorf("target embed template slug is required for replacement")
		}
		if suggestedSlug != "" && suggestedSlug != slug {
			return nil, fmt.Errorf("archive top-level directory %q does not match target template slug %q", suggestedSlug, slug)
		}
	} else if slug == "" {
		slug = suggestedSlug
	}
	if err := pkgstore.ValidateSlug(slug); err != nil {
		return nil, fmt.Errorf("embed template slug is required (use a single top-level directory in the ZIP or specify a slug): %w", err)
	}

	var parsed Manifest
	if err := json.Unmarshal(files["embed.json"], &parsed); err != nil {
		return nil, fmt.Errorf("invalid embed.json: %w", err)
	}
	parsed.Slug = slug
	if strings.TrimSpace(parsed.Name) == "" {
		parsed.Name = slug
	}

	if !replaceOnly {
		if existing, existErr := l.Load(slug); existErr == nil && existing != nil {
			return nil, fmt.Errorf("embed template %q already exists; use Replace to update it", slug)
		}
	}

	memSet := pongo2.NewSet("validate-"+slug, &sandboxedMemLoader{files: files})
	if _, err := memSet.FromFile("template.html"); err != nil {
		return nil, fmt.Errorf("template.html syntax or include error: %w", err)
	}

	var incompatible []string
	for _, em := range existingEmbeds {
		if em == nil || em.Template != slug {
			continue
		}
		if !parsed.SupportsSource(em.SourceType) {
			incompatible = append(incompatible, fmt.Sprintf("%s (%s)", em.Slug, em.SourceType))
		}
	}
	if len(incompatible) > 0 {
		return nil, fmt.Errorf("template %q does not support source_types required by existing embeds: %s", slug, strings.Join(incompatible, ", "))
	}

	if l.PkgStore != nil {
		if _, err := l.PkgStore.Publish(context.Background(), pkgstore.PublishInput{
			Kind:      pkgstore.KindEmbed,
			Slug:      slug,
			Version:   parsed.Version,
			SourceZip: rawZip,
			Files:     files,
			CreatedBy: createdBy,
		}); err != nil {
			return nil, err
		}
		l.InvalidateCache()
	} else {
		if err := pkgstore.InstallToFilesystemAtomic(files, l.EmbedsDir, slug); err != nil {
			return nil, err
		}
		l.InvalidateCache()
	}
	return l.Load(slug)
}

// Rollback reverts a pkgstore embed template to its previous stored release.
func (l *Loader) Rollback(slug string) (*Manifest, error) {
	if l.PkgStore == nil {
		return nil, fmt.Errorf("release rollback is only available in managed and stateless modes")
	}
	if _, err := l.PkgStore.RollbackToPrevious(context.Background(), pkgstore.KindEmbed, slug); err != nil {
		return nil, err
	}
	l.InvalidateCache()
	return l.Load(slug)
}

// RestoreBundled deactivates pkgstore DB overrides for slug so the image-bundled template is used.
func (l *Loader) RestoreBundled(slug string) (*Manifest, error) {
	if l.PkgStore == nil {
		return nil, fmt.Errorf("bundled restore is only available in managed and stateless modes")
	}
	if !l.hasBundled(slug) {
		return nil, fmt.Errorf("embed template %q has no bundled image version to restore", slug)
	}
	if err := l.PkgStore.RestoreBundled(context.Background(), pkgstore.KindEmbed, slug); err != nil {
		return nil, err
	}
	l.InvalidateCache()
	return l.Load(slug)
}

// CheckActivePackagesReady verifies that all active pkgstore embed templates are restored
// and valid in WorkDir without scanning remote object storage.
func (l *Loader) CheckActivePackagesReady(ctx context.Context) error {
	if l == nil || l.PkgStore == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	active, err := l.PkgStore.ListActive(ctx, pkgstore.KindEmbed)
	if err != nil {
		return fmt.Errorf("list active embed releases: %w", err)
	}
	for _, rel := range active {
		if _, err := l.Load(rel.Slug); err != nil {
			return fmt.Errorf("restore active embed template %q: %w", rel.Slug, err)
		}
	}
	return nil
}

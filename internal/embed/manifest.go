package embed

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Manifest models embeds/<slug>/embed.json.
type Manifest struct {
	Slug        string         `json:"-"`
	Dir         string         `json:"-"`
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
	manifest *Manifest
	modTime  time.Time
}

// Loader discovers embed templates in EmbedsDir with mtime-validated manifest caching.
type Loader struct {
	EmbedsDir string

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

func isValidTemplateSlug(slug string) bool {
	if slug == "" || slug == "." || slug == ".." || filepath.Base(slug) != slug {
		return false
	}
	if strings.ContainsAny(slug, `/\`) {
		return false
	}
	return true
}

// Load reads embeds/<slug>/embed.json (cached by file mtime) and verifies template.html exists.
func (l *Loader) Load(slug string) (*Manifest, error) {
	if !isValidTemplateSlug(slug) {
		return nil, fmt.Errorf("invalid embed template slug %q", slug)
	}
	dir := filepath.Join(l.EmbedsDir, slug)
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

	l.mu.RLock()
	if entry, ok := l.manifestCache[slug]; ok && entry.modTime.Equal(modTime) {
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
	if strings.TrimSpace(m.Name) == "" {
		m.Name = slug
	}

	l.mu.Lock()
	if l.manifestCache == nil {
		l.manifestCache = make(map[string]cachedManifest)
	}
	l.manifestCache[slug] = cachedManifest{manifest: &m, modTime: modTime}
	l.mu.Unlock()

	return &m, nil
}

// List discovers all valid embed templates in EmbedsDir sorted by slug ("text-list", "card-grid" first).
func (l *Loader) List() ([]*Manifest, error) {
	entries, err := os.ReadDir(l.EmbedsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Manifest
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		m, err := l.Load(e.Name())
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

// ReadStyleCSS reads embeds/<slug>/style.css if present.
func (l *Loader) ReadStyleCSS(slug string) string {
	if !isValidTemplateSlug(slug) {
		return ""
	}
	p := filepath.Join(l.EmbedsDir, slug, "style.css")
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(raw)
}

package theme

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
)

// Manifest models TypeDock's themes/<slug>/theme.json.
type Manifest struct {
	Slug        string                  `json:"-"`
	Dir         string                  `json:"-"`
	HasPreview  bool                    `json:"-"`
	PreviewFile string                  `json:"-"`
	Name        string                  `json:"name"`
	Version     string                  `json:"version"`
	Description string                  `json:"description"`
	Author      string                  `json:"author"`
	Settings    map[string]SettingGroup `json:"settings"`
	Menus       map[string]MenuDef      `json:"menus"`
	Slots       map[string]SlotDef      `json:"slots"`
	Templates   map[string]string       `json:"templates"`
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
	manifest *Manifest
	modTime  time.Time
}

// Loader discovers and activates themes on disk with mtime-validated manifest caching.
type Loader struct {
	ThemesDir string
	Site      *content.SiteService
	Slots     *component.SlotService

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

// Load reads a single theme's theme.json (cached by file mtime).
func (l *Loader) Load(slug string) (*Manifest, error) {
	if slug == "" || slug == "." || slug == ".." || filepath.Base(slug) != slug {
		return nil, fmt.Errorf("invalid theme slug %q", slug)
	}
	dir := filepath.Join(l.ThemesDir, slug)
	manifestPath := filepath.Join(dir, "theme.json")

	fi, err := os.Stat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read theme.json for %q: %w", slug, err)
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
		return nil, fmt.Errorf("read theme.json for %q: %w", slug, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse theme.json for %q: %w", slug, err)
	}
	m.Slug = slug
	m.Dir = dir
	if m.Name == "" {
		m.Name = slug
	}
	for _, candidate := range []string{"assets/screenshot.svg", "assets/screenshot.png", "screenshot.png", "screenshot.svg"} {
		if _, err := os.Stat(filepath.Join(dir, candidate)); err == nil {
			m.HasPreview = true
			m.PreviewFile = candidate
			break
		}
	}

	l.mu.Lock()
	if l.manifestCache == nil {
		l.manifestCache = make(map[string]cachedManifest)
	}
	l.manifestCache[slug] = cachedManifest{manifest: &m, modTime: modTime}
	l.mu.Unlock()

	return &m, nil
}

// List discovers all valid themes in ThemesDir sorted by slug ("default" first).
func (l *Loader) List() ([]*Manifest, error) {
	entries, err := os.ReadDir(l.ThemesDir)
	if err != nil {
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

// Active returns the currently active theme manifest (falling back to "default").
func (l *Loader) Active() (*Manifest, error) {
	slug := "default"
	if l.Site != nil {
		slug = l.Site.Info().ActiveTheme
	}
	m, err := l.Load(slug)
	if err != nil && slug != "default" {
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

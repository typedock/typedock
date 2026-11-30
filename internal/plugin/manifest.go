package plugin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
)

var validSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Manifest represents plugins/<slug>/plugin.json (or a native Go plugin descriptor).
type Manifest struct {
	Slug        string   `json:"slug"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Author      string   `json:"author,omitempty"`
	Entry       string   `json:"entry,omitempty"` // JS entrypoint, defaults to "plugin.js"
	Provides    []string `json:"provides,omitempty"`
	AdminCSP    string   `json:"admin_csp,omitempty"`
	Migrations  []string `json:"migrations,omitempty"`
	Native      bool     `json:"-"`
	Dir         string   `json:"-"`
}

// AdminMenuItem describes an entry displayed under "Plugins" in the admin sidebar.
type AdminMenuItem struct {
	PluginSlug string
	Label      string
	Path       string // e.g. /admin/plugins/redirect
}

// RedirectMatch is returned by plugin redirect resolvers.
type RedirectMatch struct {
	Target string
	Status int // 301, 302, 307, 308
}

// RedirectResolver inspects an incoming request path and optionally returns a redirect target.
type RedirectResolver func(path string, r *http.Request) *RedirectMatch

// PluginInfo summarizes an installed plugin (JS drop-in or Go native) for the admin UI.
type PluginInfo struct {
	Manifest   *Manifest
	Enabled    bool
	LoadError  string
	AdminEntry string // e.g. /admin/plugins/<slug>
}

// NativePlugin is implemented by bundled Go modules (backup, import-wordpress, image-optimizer, cloud-storage).
type NativePlugin interface {
	Manifest() *Manifest
	Init(ctx *NativeContext) error
	Shutdown() error
}

// LoadManifest reads and validates a plugin.json file.
func LoadManifest(pluginDir string) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(pluginDir, "plugin.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse plugin.json: %w", err)
	}
	if m.Slug == "" {
		m.Slug = filepath.Base(pluginDir)
	}
	if !validSlugRe.MatchString(m.Slug) {
		return nil, fmt.Errorf("invalid plugin slug %q", m.Slug)
	}
	if m.Name == "" {
		m.Name = m.Slug
	}
	if m.Version == "" {
		m.Version = "1.0.0"
	}
	if m.Entry == "" {
		m.Entry = "plugin.js"
	}
	m.Dir = pluginDir
	return &m, nil
}

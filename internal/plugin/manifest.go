package plugin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/reader"
)

// SupportedPluginAPIVersion is the plugin manifest API version supported by this binary.
const SupportedPluginAPIVersion = 1

var validSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Manifest represents plugins/<slug>/plugin.json (or a native Go plugin descriptor).
type Manifest struct {
	Slug             string   `json:"slug"`
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	APIVersion       int      `json:"api_version,omitempty"`
	RequiresTypeDock string   `json:"requires_typedock,omitempty"`
	Description      string   `json:"description"`
	Author           string   `json:"author,omitempty"`
	Entry            string   `json:"entry,omitempty"` // JS entrypoint, defaults to "plugin.js"
	Provides         []string `json:"provides,omitempty"`
	ReaderScopes     []string `json:"reader_scopes,omitempty"`
	AdminCSP         string   `json:"admin_csp,omitempty"`
	Migrations       []string `json:"migrations,omitempty"`
	Native           bool     `json:"-"`
	Dir              string   `json:"-"`
	ContentHash      string   `json:"-"`
	IsOverride       bool     `json:"-"`
	HasBundled       bool     `json:"-"`
	HasPrevious      bool     `json:"-"`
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

// PluginCapabilities summarizes the extension points provided by a plugin,
// derived from its manifest, live registrations (when enabled), and static entry inspection.
type PluginCapabilities struct {
	SourceProviders []string
	Components      []string
	HasSource       bool
	HasBlocks       bool
	HasRedirect     bool
	HasReaderAuth   bool
	HasPublicRoute  bool
	HasAdminUI      bool
	HasEventHooks   bool
}

// PluginInfo summarizes an installed plugin (JS drop-in or Go native) for the admin UI.
type PluginInfo struct {
	Manifest                *Manifest
	Enabled                 bool
	LoadError               string
	AdminEntry              string // e.g. /admin/plugins/<slug>
	StatelessDisabledReason string // non-empty when disabled/managed by stateless runtime
	Capabilities            PluginCapabilities
}

// NativePlugin is implemented by bundled Go modules (backup, import-wordpress, image-optimizer, cloud-storage).
type NativePlugin interface {
	Manifest() *Manifest
	Init(ctx *NativeContext) error
	Shutdown() error
}

// validatePluginRelativePath ensures a manifest file reference (entry or migration)
// is a clean relative path that cannot traverse outside the plugin directory.
func validatePluginRelativePath(rel string) error {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return fmt.Errorf("empty plugin file path")
	}
	if strings.ContainsRune(rel, '\x00') {
		return fmt.Errorf("invalid null byte in plugin path")
	}
	// Reject both POSIX and Windows-style absolute/drive paths or backslash traversal.
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) || filepath.IsAbs(rel) || strings.Contains(rel, ":") {
		return fmt.Errorf("plugin path %q must be relative", rel)
	}
	if strings.Contains(rel, `\`) {
		return fmt.Errorf("plugin path %q must use forward slashes", rel)
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return fmt.Errorf("plugin path %q escapes plugin directory", rel)
	}
	return nil
}

// resolveContainedPluginPath resolves rel inside pluginDir and verifies that even after
// resolving symbolic links, the target remains strictly inside pluginDir.
func resolveContainedPluginPath(pluginDir, rel string) (string, error) {
	if err := validatePluginRelativePath(rel); err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(pluginDir)
	if err != nil {
		return "", err
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(realDir, filepath.FromSlash(rel))
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	prefix := realDir + string(filepath.Separator)
	if !strings.HasPrefix(realTarget, prefix) {
		return "", fmt.Errorf("plugin file %q resolves outside plugin directory", rel)
	}
	return realTarget, nil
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
	if err := m.ValidateCompatibility(); err != nil {
		return nil, err
	}
	if m.Entry == "" {
		m.Entry = "plugin.js"
	}
	if err := validatePluginRelativePath(m.Entry); err != nil {
		return nil, fmt.Errorf("invalid plugin entry: %w", err)
	}
	for _, mig := range m.Migrations {
		if err := validatePluginRelativePath(mig); err != nil {
			return nil, fmt.Errorf("invalid plugin migration path: %w", err)
		}
	}
	if len(m.ReaderScopes) > 0 {
		if err := reader.ValidateManifestReaderScopes(m.ReaderScopes); err != nil {
			return nil, fmt.Errorf("invalid plugin reader_scopes: %w", err)
		}
	}
	m.Dir = pluginDir
	return &m, nil
}

// ValidateCompatibility verifies that the plugin manifest targets a supported API version
// and is compatible with the running TypeDock binary version.
func (m *Manifest) ValidateCompatibility() error {
	if m == nil {
		return fmt.Errorf("plugin manifest is nil")
	}
	if m.APIVersion == 0 {
		m.APIVersion = SupportedPluginAPIVersion
	}
	if m.APIVersion != SupportedPluginAPIVersion {
		return fmt.Errorf("plugin %q requires unsupported api_version %d (supported: %d)", m.Slug, m.APIVersion, SupportedPluginAPIVersion)
	}
	if m.RequiresTypeDock != "" {
		ok, err := core.SatisfiesMinVersion(core.Version, m.RequiresTypeDock)
		if err != nil {
			return fmt.Errorf("plugin %q has invalid requires_typedock %q: %w", m.Slug, m.RequiresTypeDock, err)
		}
		if !ok {
			return fmt.Errorf("plugin %q requires TypeDock %s (running %s)", m.Slug, m.RequiresTypeDock, core.Version)
		}
	}
	return nil
}

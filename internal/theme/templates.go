package theme

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/core"
)

// CustomTemplateOption describes a selectable custom layout discovered in a theme's layouts/ directory.
type CustomTemplateOption struct {
	Name  string // Template stem without ".html", e.g. "page-docs" or "single-landing"
	File  string // Layout filename, e.g. "page-docs.html"
	Label string // Human-friendly display label
}

// CustomTemplatePrefix returns the filename prefix convention for custom layouts of postType.
func CustomTemplatePrefix(postType string) string {
	switch postType {
	case "page":
		return "page-"
	case "post":
		return "single-"
	default:
		return ""
	}
}

// DefaultLayoutForPostType returns the default layout filename for a post or page.
func DefaultLayoutForPostType(postType string) string {
	if postType == "page" {
		return "page.html"
	}
	return "single.html"
}

// NormalizeCustomTemplate validates a stored or submitted template identifier for postType
// and returns the canonical stem (without ".html"), or "" if empty/invalid.
func NormalizeCustomTemplate(postType, raw string) string {
	prefix := CustomTemplatePrefix(postType)
	if prefix == "" {
		return ""
	}
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".html")
	if s == "" || len(s) > 64 || !strings.HasPrefix(s, prefix) {
		return ""
	}
	suffix := strings.TrimPrefix(s, prefix)
	if suffix == "" || !isSafeTemplateStem(suffix) {
		return ""
	}
	return s
}

func isSafeTemplateStem(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isSep := c == '-' || c == '_'
		if i == 0 && !(isAlpha || isDigit) {
			return false
		}
		if !(isAlpha || isDigit || isSep) {
			return false
		}
	}
	return true
}

func formatTemplateLabel(prefix, stem string) string {
	raw := strings.TrimPrefix(stem, prefix)
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '-' || r == '_'
	})
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = core.CapitalizeFirst(p)
	}
	if len(parts) == 0 {
		return stem
	}
	return strings.Join(parts, " ")
}

func lookupTemplateLabel(stem, file string, manifests ...*Manifest) string {
	for _, m := range manifests {
		if m == nil || len(m.Templates) == 0 {
			continue
		}
		if lbl := strings.TrimSpace(m.Templates[stem]); lbl != "" {
			return lbl
		}
		if lbl := strings.TrimSpace(m.Templates[file]); lbl != "" {
			return lbl
		}
	}
	return ""
}

// ListCustomTemplates discovers custom layouts in the active theme's layouts/ directory
// (with fallback to themes/default/layouts/) matching the prefix for postType ("page-" or "single-").
func (l *Loader) ListCustomTemplates(postType string) []CustomTemplateOption {
	prefix := CustomTemplatePrefix(postType)
	if l == nil || prefix == "" {
		return nil
	}

	activeSlug := "default"
	var activeManifest *Manifest
	if m, err := l.Active(); err == nil && m != nil {
		activeManifest = m
		activeSlug = m.Slug
	}
	var defaultManifest *Manifest
	if activeSlug != "default" {
		defaultManifest, _ = l.Load("default")
	}

	dirs := []string{filepath.Join(l.ThemesDir, activeSlug, "layouts")}
	if activeSlug != "default" {
		dirs = append(dirs, filepath.Join(l.ThemesDir, "default", "layouts"))
	}

	seen := map[string]bool{}
	var opts []CustomTemplateOption
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".html") {
				continue
			}
			stem := NormalizeCustomTemplate(postType, name)
			if stem == "" || seen[stem] {
				continue
			}
			seen[stem] = true
			label := lookupTemplateLabel(stem, name, activeManifest, defaultManifest)
			if label == "" {
				label = formatTemplateLabel(prefix, stem)
			}
			opts = append(opts, CustomTemplateOption{
				Name:  stem,
				File:  stem + ".html",
				Label: label,
			})
		}
	}

	sort.Slice(opts, func(i, j int) bool {
		li := strings.ToLower(opts[i].Label)
		lj := strings.ToLower(opts[j].Label)
		if li != lj {
			return li < lj
		}
		return opts[i].Name < opts[j].Name
	})
	return opts
}

// ResolveLayout returns the validated layout filename (e.g. "page-docs.html") if it exists
// in the active theme or themes/default fallback; otherwise returns the default layout ("page.html" or "single.html").
func (l *Loader) ResolveLayout(postType, requested string) string {
	def := DefaultLayoutForPostType(postType)
	if l == nil {
		return def
	}
	stem := NormalizeCustomTemplate(postType, requested)
	if stem == "" {
		return def
	}
	activeSlug := "default"
	if m, err := l.Active(); err == nil && m != nil {
		activeSlug = m.Slug
	}
	fl := &fallbackLoader{
		activeDir:  filepath.Join(l.ThemesDir, activeSlug),
		defaultDir: filepath.Join(l.ThemesDir, "default"),
	}
	file := stem + ".html"
	if fl.resolveRel("layouts/"+file) != "" {
		return file
	}
	return def
}

// ResolveLayout resolves a custom layout for postType against the active theme (with safe fallback).
func (e *Engine) ResolveLayout(postType, requested string) string {
	if e == nil || e.Loader == nil {
		return DefaultLayoutForPostType(postType)
	}
	return e.Loader.ResolveLayout(postType, requested)
}

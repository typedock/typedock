package theme

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/flosch/pongo2/v6"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

func init() {
	// Register useful TypeDock filters globally in Pongo2.
	_ = pongo2.RegisterFilter("short_date", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
		s := in.String()
		if len(s) >= 10 {
			return pongo2.AsValue(s[:10]), nil
		}
		return in, nil
	})
	_ = pongo2.RegisterFilter("slug_path", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
		return pongo2.AsValue(content.EncodeSlugPath(in.String())), nil
	})
	_ = pongo2.RegisterFilter("excerpt", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
		maxRunes := 160
		if param != nil && !param.IsNil() {
			if n := param.Integer(); n > 0 {
				maxRunes = n
			}
		}
		return pongo2.AsValue(content.TruncatePlainText(in.String(), maxRunes)), nil
	})
}

// fallbackLoader resolves templates in the active theme directory first, then falls back to themes/default.
type fallbackLoader struct {
	activeDir  string
	defaultDir string
}

func (l *fallbackLoader) Abs(base, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	if base != "" {
		relBase := base
		for _, root := range []string{l.activeDir, l.defaultDir} {
			if strings.HasPrefix(base, root+string(filepath.Separator)) {
				relBase = strings.TrimPrefix(base, root+string(filepath.Separator))
				break
			}
		}
		candidateRel := filepath.Clean(filepath.Join(filepath.Dir(relBase), name))
		if p := l.resolveRel(candidateRel); p != "" {
			return p
		}
	}
	if p := l.resolveRel(filepath.Clean(name)); p != "" {
		return p
	}
	return filepath.Join(l.activeDir, name)
}

func (l *fallbackLoader) resolveRel(rel string) string {
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "/")
	if strings.Contains(rel, "..") {
		return ""
	}
	pActive := filepath.Join(l.activeDir, filepath.FromSlash(rel))
	if _, err := os.Stat(pActive); err == nil {
		return pActive
	}
	if l.defaultDir != "" && l.defaultDir != l.activeDir {
		pDefault := filepath.Join(l.defaultDir, filepath.FromSlash(rel))
		if _, err := os.Stat(pDefault); err == nil {
			return pDefault
		}
	}
	return ""
}

func (l *fallbackLoader) Get(path string) (io.Reader, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

type cachedTemplate struct {
	tpl     *pongo2.Template
	maxTime time.Time
}

// Engine renders Pongo2 dynamic theme layouts and component templates with mtime-based auto-reload caching.
type Engine struct {
	Loader   *Loader
	Settings *SettingsService
	Menus    *content.MenuService
	Site     *content.SiteService

	mu    sync.RWMutex
	cache map[string]cachedTemplate
}

func NewEngine(loader *Loader, settings *SettingsService, menus *content.MenuService, site *content.SiteService) *Engine {
	return &Engine{
		Loader:   loader,
		Settings: settings,
		Menus:    menus,
		Site:     site,
		cache:    make(map[string]cachedTemplate),
	}
}

func (e *Engine) getTemplate(themeSlug, relPath string) (*pongo2.Template, error) {
	activeDir := filepath.Join(e.Loader.ThemesDir, themeSlug)
	defaultDir := filepath.Join(e.Loader.ThemesDir, "default")

	maxMtime := maxThemeMtime(activeDir, defaultDir)
	cacheKey := themeSlug + ":" + relPath

	e.mu.RLock()
	if entry, ok := e.cache[cacheKey]; ok && !maxMtime.After(entry.maxTime) {
		e.mu.RUnlock()
		return entry.tpl, nil
	}
	e.mu.RUnlock()

	fl := &fallbackLoader{activeDir: activeDir, defaultDir: defaultDir}
	absPath := fl.resolveRel(relPath)
	if absPath == "" {
		return nil, fmt.Errorf("template %q not found in theme %q", relPath, themeSlug)
	}
	ts := pongo2.NewSet("theme:"+themeSlug, fl)
	tpl, err := ts.FromFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("parse template %s: %w", relPath, err)
	}

	e.mu.Lock()
	e.cache[cacheKey] = cachedTemplate{tpl: tpl, maxTime: maxMtime}
	e.mu.Unlock()
	return tpl, nil
}

// RenderComponent implements component.TemplateExecutor.
func (e *Engine) RenderComponent(templateName string, data map[string]any) (string, error) {
	m, err := e.Loader.Active()
	if err != nil {
		return "", err
	}
	relPath := filepath.ToSlash(filepath.Join("components", templateName))
	tpl, err := e.getTemplate(m.Slug, relPath)
	if err != nil {
		return "", err
	}
	ctx := pongo2.Context{}
	for k, v := range data {
		ctx[k] = v
	}
	return tpl.Execute(ctx)
}

// HasLayout checks if a layout exists in the active theme (or default fallback).
func (e *Engine) HasLayout(layoutName string) bool {
	m, err := e.Loader.Active()
	if err != nil {
		return false
	}
	fl := &fallbackLoader{
		activeDir:  filepath.Join(e.Loader.ThemesDir, m.Slug),
		defaultDir: filepath.Join(e.Loader.ThemesDir, "default"),
	}
	return fl.resolveRel("layouts/"+layoutName) != ""
}

// RenderLayout renders a theme layout (e.g. "home.html", "archive.html", "single.html", "page.html")
// injecting standard TypeDock theme variables, theme settings, CSS variables, slots, and menus.
func (e *Engine) RenderLayout(layoutName string, data map[string]any, compRenderer *component.Renderer, rc *component.RenderContext) (string, error) {
	m, err := e.Loader.Active()
	if err != nil {
		return "", err
	}
	tpl, err := e.getTemplate(m.Slug, "layouts/"+layoutName)
	if err != nil {
		return "", err
	}

	if rc == nil {
		rc = &component.RenderContext{PostsArchiveSlug: "posts"}
	}
	mergedSettings := e.Settings.All(m)
	cssVars := RenderCSSVariables(m, mergedSettings)

	siteInfo := content.SiteInfo{Name: "TypeDock", Language: "ja", PostsArchiveSlug: "posts", PostsArchiveLabel: "Posts"}
	if e.Site != nil {
		siteInfo = e.Site.Info()
	}

	faviconURL := strings.TrimSpace(siteInfo.FaviconURL)
	if faviconURL == "" {
		faviconURL = rc.URL(core.DefaultFaviconPath)
	} else if rc.BasePath == "" || !strings.HasPrefix(faviconURL, rc.BasePath+"/") {
		faviconURL = rc.URL(faviconURL)
	}

	ctx := pongo2.Context{
		"site": map[string]any{
			"name":                siteInfo.Name,
			"description":         siteInfo.Description,
			"locale":              siteInfo.Language,
			"posts_archive_slug":  siteInfo.PostsArchiveSlug,
			"posts_archive_label": siteInfo.PostsArchiveLabel,
			"favicon_url":         faviconURL,
		},
		"theme": map[string]any{
			"slug":          m.Slug,
			"name":          m.Name,
			"version":       m.Version,
			"url":           rc.URL("/themes/" + m.Slug),
			"settings":      mergedSettings,
			"css_vars":      cssVars,
			"custom_css":    e.Settings.Get(m, "advanced.custom_css", ""),
			"font_family":   e.Settings.Get(m, "typography.font_family", "serif"),
			"sidebar":       e.Settings.Get(m, "layout.sidebar", "right"),
			"width":         e.Settings.Get(m, "layout.content_width", "normal"),
			"header_layout": e.Settings.Get(m, "header.layout", "left"),
			"header_sticky": e.Settings.Get(m, "header.sticky", true),
		},
		"base_path":    rc.BasePath,
		"current_year": time.Now().Year(),
		"url": func(p string) string {
			return rc.URL(p)
		},
		"asset": func(p string) string {
			rel := strings.TrimPrefix(p, "/")
			u := rc.URL("/themes/" + m.Slug + "/assets/" + rel)
			assetsRoot := ""
			if m.Dir != "" {
				assetsRoot = filepath.Join(m.Dir, "assets")
			}
			return core.AppendVersionQuery(u, core.SafeAssetVersion(assetsRoot, rel))
		},
		"theme_setting": func(args ...*pongo2.Value) *pongo2.Value {
			if len(args) == 0 {
				return pongo2.AsValue("")
			}
			var def any = ""
			if len(args) > 1 {
				def = args[1].Interface()
			}
			return pongo2.AsValue(e.Settings.Get(m, args[0].String(), def))
		},
		"slot": func(name string) *pongo2.Value {
			if compRenderer == nil {
				return pongo2.AsSafeValue("")
			}
			return pongo2.AsSafeValue(compRenderer.RenderSlot(name, rc))
		},
		"component": func(args ...*pongo2.Value) *pongo2.Value {
			if compRenderer == nil || len(args) == 0 {
				return pongo2.AsSafeValue("")
			}
			name := args[0].String()
			var params map[string]any
			if len(args) > 1 && args[1] != nil && !args[1].IsNil() {
				if pm, ok := args[1].Interface().(map[string]any); ok {
					params = pm
				}
			}
			out, err := compRenderer.Render(name, params, rc)
			if err != nil {
				return pongo2.AsSafeValue("")
			}
			return pongo2.AsSafeValue(out)
		},
		"menu": func(location string) []map[string]any {
			if e.Menus == nil {
				return nil
			}
			menuObj, err := e.Menus.GetByLocation(location)
			if err != nil || menuObj == nil {
				if location == "header" {
					menuObj, _ = e.Menus.GetByLocation("primary")
				}
				if menuObj == nil {
					return nil
				}
			}
			return menuItemsForTemplate(menuObj.Items, rc)
		},
	}

	for k, v := range data {
		ctx[k] = v
	}

	return tpl.Execute(ctx)
}

func menuItemsForTemplate(items []*content.MenuItem, rc *component.RenderContext) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"id":        it.ID,
			"label":     it.Label,
			"url":       rc.URL(it.URL),
			"css_class": it.CSSClass,
			"icon":      it.Icon,
			"children":  menuItemsForTemplate(it.Children, rc),
		})
	}
	return out
}

func maxThemeMtime(dirs ...string) time.Time {
	var latest time.Time
	seen := map[string]bool{}
	for _, d := range dirs {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		_ = filepath.WalkDir(d, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".html") && !strings.HasSuffix(path, ".json") {
				return nil
			}
			if info, err := entry.Info(); err == nil {
				if info.ModTime().After(latest) {
					latest = info.ModTime()
				}
			}
			return nil
		})
	}
	return latest
}

package theme

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/flosch/pongo2/v6"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/pkgstore"
)

func init() {
	// Register useful TypeDock filters globally in Pongo2.
	_ = pongo2.RegisterFilter("short_date", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
		runes := []rune(in.String())
		if len(runes) >= 10 {
			return pongo2.AsValue(string(runes[:10])), nil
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

type templateDep struct {
	path    string
	modTime time.Time
}

// fallbackLoader resolves templates in the active theme directory first, then falls back to themes/default.
// It also records the exact files read (and any absent active-theme override paths) so Engine can
// validate cached templates with a few targeted os.Stat calls instead of walking entire directories.
type fallbackLoader struct {
	activeDir  string
	defaultDir string

	mu            sync.Mutex
	deps          []templateDep
	seenDeps      map[string]bool
	missingActive []string
	seenMissing   map[string]bool
}

func (l *fallbackLoader) recordMissing(p string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seenMissing == nil {
		l.seenMissing = map[string]bool{}
	}
	if !l.seenMissing[p] {
		l.seenMissing[p] = true
		l.missingActive = append(l.missingActive, p)
	}
}

func (l *fallbackLoader) recordDep(p string, mt time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seenDeps == nil {
		l.seenDeps = map[string]bool{}
	}
	if !l.seenDeps[p] {
		l.seenDeps[p] = true
		l.deps = append(l.deps, templateDep{path: p, modTime: mt})
	}
}

func (l *fallbackLoader) isFresh() bool {
	l.mu.Lock()
	deps := make([]templateDep, len(l.deps))
	copy(deps, l.deps)
	missing := make([]string, len(l.missingActive))
	copy(missing, l.missingActive)
	l.mu.Unlock()

	if len(deps) == 0 {
		return false
	}
	for _, d := range deps {
		fi, err := os.Stat(d.path)
		if err != nil || !fi.ModTime().Equal(d.modTime) {
			return false
		}
	}
	for _, p := range missing {
		if _, err := os.Stat(p); err == nil {
			return false
		}
	}
	return true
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
			l.recordMissing(pActive)
			return pDefault
		}
	}
	return ""
}

func (l *fallbackLoader) Get(path string) (io.Reader, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	l.recordDep(path, fi.ModTime())
	return bytes.NewReader(b), nil
}

type cachedTemplate struct {
	tpl    *pongo2.Template
	loader *fallbackLoader
}

func (c cachedTemplate) isFresh() bool {
	return c.loader != nil && c.loader.isFresh()
}

// Engine renders Pongo2 dynamic theme layouts and component templates with per-file mtime auto-reload caching.
type Engine struct {
	Loader       *Loader
	Settings     *SettingsService
	Menus        *content.MenuService
	Site         *content.SiteService
	MediaBaseURL string

	mu      sync.RWMutex
	cache   map[string]cachedTemplate
	locales i18n.Files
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

func (e *Engine) resolveDefaultDir() string {
	if e.Loader != nil {
		if dm, err := e.Loader.Load("default"); err == nil && dm != nil && dm.Dir != "" {
			return dm.Dir
		}
		return filepath.Join(e.Loader.ThemesDir, "default")
	}
	return ""
}

func (e *Engine) getTemplate(themeSlug, relPath string) (*pongo2.Template, error) {
	if e.Loader != nil {
		if m, err := e.Loader.Load(themeSlug); err == nil && m != nil {
			return e.getTemplateForManifest(m, relPath)
		}
	}
	return e.getTemplateForManifest(&Manifest{
		Slug: themeSlug,
		Dir:  filepath.Join(e.Loader.ThemesDir, themeSlug),
	}, relPath)
}

func (e *Engine) getTemplateForManifest(m *Manifest, relPath string) (*pongo2.Template, error) {
	activeDir := m.Dir
	if activeDir == "" {
		activeDir = filepath.Join(e.Loader.ThemesDir, m.Slug)
	}
	defaultDir := e.resolveDefaultDir()
	cacheKey := m.Slug + ":" + m.ContentHash + ":" + defaultDir + ":" + relPath

	e.mu.RLock()
	entry, ok := e.cache[cacheKey]
	e.mu.RUnlock()
	if ok && entry.isFresh() {
		return entry.tpl, nil
	}

	fl := &fallbackLoader{activeDir: activeDir, defaultDir: defaultDir}
	absPath := fl.resolveRel(relPath)
	if absPath == "" {
		return nil, fmt.Errorf("template %q not found in theme %q", relPath, m.Slug)
	}
	ts := pongo2.NewSet("theme:"+m.Slug, fl)
	tpl, err := ts.FromFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("parse template %s: %w", relPath, err)
	}

	e.mu.Lock()
	e.cache[cacheKey] = cachedTemplate{
		tpl:    tpl,
		loader: fl,
	}
	e.mu.Unlock()
	return tpl, nil
}

func (e *Engine) translationContext(themeDir, locale string, ctx pongo2.Context) {
	if locale == "" && e.Site != nil {
		locale = e.Site.Info().Language
	}
	if locale = i18n.Normalize(locale); locale == "" {
		locale = "en"
	}
	primary := i18n.Primary(locale)
	themeDir = filepath.Join(themeDir, "locales")
	defaultDir := filepath.Join(e.resolveDefaultDir(), "locales")
	var translator i18n.Translator
	for _, dir := range []string{themeDir, defaultDir} {
		if locale != "en" {
			translator = append(translator, e.locales.Load(dir, locale))
		}
		if primary != locale && primary != "en" {
			translator = append(translator, e.locales.Load(dir, primary))
		}
	}
	translator = append(translator, e.locales.Load(themeDir, "en"), e.locales.Load(defaultDir, "en"))
	site, ok := ctx["site"].(map[string]any)
	if !ok {
		site = make(map[string]any)
		ctx["site"] = site
	}
	site["locale"] = locale
	site["dir"] = i18n.Dir(locale)
	ctx["t"] = func(key string, args ...*pongo2.Value) string {
		vars := make(map[string]any, len(args)/2)
		for i := 0; i+1 < len(args); i += 2 {
			vars[args[i].String()] = args[i+1].Interface()
		}
		return translator.Text(key, vars)
	}
}

// RenderComponent implements component.TemplateExecutor.
func (e *Engine) RenderComponent(templateName string, data map[string]any) (string, error) {
	m, err := e.Loader.Active()
	if err != nil {
		return "", err
	}
	relPath := filepath.ToSlash(filepath.Join("components", templateName))
	tpl, err := e.getTemplateForManifest(m, relPath)
	if err != nil {
		return "", err
	}
	ctx := pongo2.Context{}
	for k, v := range data {
		ctx[k] = v
	}
	locale, _ := data["locale"].(string)
	e.translationContext(m.Dir, locale, ctx)
	return tpl.Execute(ctx)
}

// HasLayout checks if a layout exists in the active theme (or default fallback).
func (e *Engine) HasLayout(layoutName string) bool {
	m, err := e.Loader.Active()
	if err != nil {
		return false
	}
	activeDir := m.Dir
	if activeDir == "" {
		activeDir = filepath.Join(e.Loader.ThemesDir, m.Slug)
	}
	fl := &fallbackLoader{
		activeDir:  activeDir,
		defaultDir: e.resolveDefaultDir(),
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
	tpl, err := e.getTemplateForManifest(m, "layouts/"+layoutName)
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

	menuCache := map[string][]map[string]any{}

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
			"custom_css":    core.SanitizeCSS(fmt.Sprint(LookupSetting(mergedSettings, "advanced.custom_css", ""))),
			"font_family":   LookupSetting(mergedSettings, "typography.font_family", "serif"),
			"sidebar":       LookupSetting(mergedSettings, "layout.sidebar", "right"),
			"width":         LookupSetting(mergedSettings, "layout.content_width", "normal"),
			"header_layout": LookupSetting(mergedSettings, "header.layout", "left"),
			"header_sticky": LookupSetting(mergedSettings, "header.sticky", true),
		},
		"base_path":    rc.BasePath,
		"current_year": time.Now().Year(),
		"url": func(p string) string {
			return rc.URL(p)
		},
		"url_for_locale": func(locale, p string) string {
			return rc.URLForLocale(locale, p)
		},
		"asset": func(p string) string {
			rel := strings.TrimPrefix(p, "/")
			if m.IsOverride && m.ContentHash != "" {
				return core.MediaPublicURL(e.MediaBaseURL, rc.BasePath, pkgstore.PublicAssetURLPath(pkgstore.KindTheme, m.Slug, m.ContentHash, rel))
			}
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
			return pongo2.AsValue(LookupSetting(mergedSettings, args[0].String(), def))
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
			if cached, ok := menuCache[location]; ok {
				return cached
			}
			menuObj, err := e.Menus.GetByLocationInLocale(rc.Locale, location)
			if err != nil || menuObj == nil {
				if location == "header" {
					menuObj, err = e.Menus.GetByLocationInLocale(rc.Locale, "primary")
					if err != nil {
						return nil
					}
				}
				if menuObj == nil {
					menuCache[location] = nil
					return nil
				}
			}
			items := menuItemsForTemplate(menuObj.Items, rc)
			menuCache[location] = items
			return items
		},
	}

	for k, v := range data {
		ctx[k] = v
	}

	e.translationContext(m.Dir, rc.Locale, ctx)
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

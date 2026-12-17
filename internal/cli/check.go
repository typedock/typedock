package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/theme"
)

// RunCheck executes `-cli check [-json]`: validates active theme, installed plugins,
// published content SEO metadata, missing image alt text, and broken internal links.
// Exit codes: 0 = ok, 2 = warnings, 1 = errors.
func RunCheck(args []string, cfg *core.Config, database *db.DB, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	rep := newCheckReport("check")

	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	extSvc := external.NewService(database, cfg.AppKey)
	info := siteSvc.Info()

	// 1. Validate active theme
	if cfg.ThemesDir != "" {
		themeDir := filepath.Join(cfg.ThemesDir, info.ActiveTheme)
		for _, item := range ValidateThemeDir(themeDir) {
			rep.add(item)
		}
	}

	// 2. Validate installed disk plugins
	if cfg.PluginsDir != "" {
		if entries, err := os.ReadDir(cfg.PluginsDir); err == nil {
			checkedPlugins := 0
			for _, ent := range entries {
				if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
					continue
				}
				checkedPlugins++
				for _, item := range ValidatePluginDir(filepath.Join(cfg.PluginsDir, ent.Name())) {
					rep.add(item)
				}
			}
			if checkedPlugins == 0 {
				rep.add(CheckItem{
					ID:      "plugins.validate",
					Status:  StatusOK,
					Message: "No disk plugins installed in plugins directory",
				})
			}
		}
	}

	// 3. Gather all published content and known internal routes for link/SEO/alt checks
	posts, _, err := postSvc.List(content.PostFilter{PostType: "post", Status: "published", Limit: 10000})
	if err != nil {
		rep.add(CheckItem{ID: "content.posts", Status: StatusError, Message: fmt.Sprintf("Failed to load posts: %v", err)})
		return rep.emitAndExit(stdout, *jsonOut)
	}
	pages, _, err := postSvc.List(content.PostFilter{PostType: "page", Status: "published", Limit: 10000})
	if err != nil {
		rep.add(CheckItem{ID: "content.pages", Status: StatusError, Message: fmt.Sprintf("Failed to load pages: %v", err)})
		return rep.emitAndExit(stdout, *jsonOut)
	}

	knownPaths := map[string]bool{
		"/":                         true,
		"/" + info.PostsArchiveSlug: true,
		"/search":                   true,
		"/feed.xml":                 true,
		"/sitemap.xml":              true,
		"/llms.txt":                 true,
		"/robots.txt":               true,
	}
	for _, p := range pages {
		knownPaths["/"+strings.Trim(p.Slug, "/")] = true
	}
	for _, p := range posts {
		knownPaths[content.PostPublicPath(p, info)] = true
		knownPaths["/"+info.PostsArchiveSlug+"/"+strings.Trim(p.Slug, "/")] = true
	}
	if cats, err := catSvc.List(); err == nil {
		for _, c := range cats {
			knownPaths[content.CategoryPublicPath(c.Slug, info)] = true
		}
	}
	if tags, err := tagSvc.List(); err == nil {
		for _, tg := range tags {
			knownPaths["/tags/"+strings.Trim(tg.Slug, "/")] = true
		}
	}
	var mountPrefixes []string
	if sources, err := extSvc.List(); err == nil {
		for _, s := range sources {
			if s.Status == "active" && s.MountPath != "" {
				mp := "/" + strings.Trim(s.MountPath, "/")
				knownPaths[mp] = true
				mountPrefixes = append(mountPrefixes, mp)
			}
		}
	}

	allPublished := make([]*content.Post, 0, len(posts)+len(pages))
	allPublished = append(allPublished, pages...)
	allPublished = append(allPublished, posts...)

	seoIssues := 0
	altIssues := 0
	linkIssues := 0

	for _, p := range allPublished {
		label := fmt.Sprintf("%s/%s", p.PostType, p.Slug)
		if strings.TrimSpace(p.MetaDescription) == "" && strings.TrimSpace(p.Excerpt) == "" {
			seoIssues++
			rep.add(CheckItem{
				ID:      "seo.missing_description." + p.ID,
				Status:  StatusWarn,
				Message: fmt.Sprintf("%s has neither meta_description nor excerpt", label),
				FixHint: "Add a concise meta_description (120-160 chars) or excerpt.",
			})
		}
		if len([]rune(strings.TrimSpace(p.Title))) > 70 {
			seoIssues++
			rep.add(CheckItem{
				ID:      "seo.title_too_long." + p.ID,
				Status:  StatusWarn,
				Message: fmt.Sprintf("%s title exceeds 70 characters (%d chars)", label, len([]rune(strings.TrimSpace(p.Title)))),
				FixHint: "Shorten the title or set a shorter seo_title.",
			})
		}

		missingAlts, links := inspectTiptapDocument(p.Body)
		if missingAlts > 0 {
			altIssues += missingAlts
			rep.add(CheckItem{
				ID:      "accessibility.missing_alt." + p.ID,
				Status:  StatusWarn,
				Message: fmt.Sprintf("%s contains %d image(s) missing alt text", label, missingAlts),
				FixHint: "Add descriptive alt text to every image node.",
			})
		}
		for _, href := range links {
			target := normalizeInternalHref(href)
			if target == "" {
				continue
			}
			if isKnownInternalPath(target, knownPaths, mountPrefixes) {
				continue
			}
			linkIssues++
			rep.add(CheckItem{
				ID:      "links.broken." + p.ID,
				Status:  StatusWarn,
				Message: fmt.Sprintf("%s links to unresolved internal path %q", label, href),
				FixHint: "Fix the link target or publish the referenced page/post.",
			})
		}
	}

	if seoIssues == 0 {
		rep.add(CheckItem{
			ID:      "seo.summary",
			Status:  StatusOK,
			Message: fmt.Sprintf("All %d published item(s) pass basic SEO checks", len(allPublished)),
		})
	}
	if altIssues == 0 {
		rep.add(CheckItem{
			ID:      "accessibility.alt_summary",
			Status:  StatusOK,
			Message: "No missing image alt text detected in published content",
		})
	}
	if linkIssues == 0 {
		rep.add(CheckItem{
			ID:      "links.summary",
			Status:  StatusOK,
			Message: "No broken internal links detected in published content",
		})
	}

	return rep.emitAndExit(stdout, *jsonOut)
}

func parseValidateArgs(name string, args []string, stderr io.Writer) (target string, jsonOut bool, err error) {
	var flagArgs []string
	var posArgs []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		} else {
			posArgs = append(posArgs, a)
		}
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonFlag := fs.Bool("json", false, "Emit machine-readable JSON output")
	if err := fs.Parse(flagArgs); err != nil {
		return "", false, err
	}
	if len(posArgs) == 0 {
		return "", false, fmt.Errorf("%s requires a slug or directory path", name)
	}
	return strings.TrimSpace(posArgs[0]), *jsonFlag, nil
}

// RunTheme executes `-cli theme validate <slug|dir> [-json]`.
func RunTheme(args []string, cfg *core.Config, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "validate" {
		return &ExitError{Code: 1, Err: errors.New("usage: typedock -cli theme validate <slug|dir> [-json]")}
	}
	target, jsonOut, err := parseValidateArgs("theme validate", args[1:], stderr)
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	dir := resolveThemeOrPluginDir(target, cfg.ThemesDir)
	rep := newCheckReport("theme validate")
	for _, it := range ValidateThemeDir(dir) {
		rep.add(it)
	}
	return rep.emitAndExit(stdout, jsonOut)
}

// RunPlugin executes `-cli plugin validate <slug|dir> [-json]`.
func RunPlugin(args []string, cfg *core.Config, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "validate" {
		return &ExitError{Code: 1, Err: errors.New("usage: typedock -cli plugin validate <slug|dir> [-json]")}
	}
	target, jsonOut, err := parseValidateArgs("plugin validate", args[1:], stderr)
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	dir := resolveThemeOrPluginDir(target, cfg.PluginsDir)
	rep := newCheckReport("plugin validate")
	for _, it := range ValidatePluginDir(dir) {
		rep.add(it)
	}
	return rep.emitAndExit(stdout, jsonOut)
}

func resolveThemeOrPluginDir(target, baseDir string) string {
	if fi, err := os.Stat(target); err == nil && fi.IsDir() {
		return target
	}
	if baseDir != "" {
		return filepath.Join(baseDir, target)
	}
	return target
}

var validThemeFieldTypes = map[string]bool{
	"color": true, "select": true, "boolean": true,
	"text": true, "textarea": true, "image": true, "number": true,
}

// ValidateThemeDir statically validates a theme directory's theme.json and required layouts.
func ValidateThemeDir(dir string) []CheckItem {
	slug := filepath.Base(filepath.Clean(dir))
	manifestPath := filepath.Join(dir, "theme.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return []CheckItem{{
			ID:      "theme.manifest." + slug,
			Status:  StatusError,
			Message: fmt.Sprintf("Cannot read %q: %v", manifestPath, err),
			FixHint: "Ensure theme.json exists at the root of the theme directory.",
		}}
	}
	var m theme.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return []CheckItem{{
			ID:      "theme.manifest." + slug,
			Status:  StatusError,
			Message: fmt.Sprintf("Invalid JSON in theme.json for %q: %v", slug, err),
			FixHint: "Fix JSON syntax errors against schemas/theme.schema.json.",
		}}
	}

	var items []CheckItem
	if strings.TrimSpace(m.Name) == "" {
		items = append(items, CheckItem{
			ID:      "theme.name." + slug,
			Status:  StatusError,
			Message: fmt.Sprintf("Theme %q theme.json is missing required \"name\" field", slug),
			FixHint: "Add a non-empty \"name\" field to theme.json.",
		})
	}
	if strings.TrimSpace(m.Version) == "" {
		items = append(items, CheckItem{
			ID:      "theme.version." + slug,
			Status:  StatusWarn,
			Message: fmt.Sprintf("Theme %q theme.json is missing \"version\"", slug),
			FixHint: "Add a semantic \"version\" string (e.g. \"1.0.0\").",
		})
	}

	// Validate setting field types.
	for gk, group := range m.Settings {
		for fk, field := range group.Fields {
			if !validThemeFieldTypes[field.Type] {
				items = append(items, CheckItem{
					ID:      fmt.Sprintf("theme.setting.%s.%s.%s", slug, gk, fk),
					Status:  StatusError,
					Message: fmt.Sprintf("Theme %q setting %s.%s uses unknown field type %q", slug, gk, fk, field.Type),
					FixHint: "Use one of: color, select, boolean, text, textarea, image, number.",
				})
			}
		}
	}

	// Validate layouts directory and core templates.
	layoutsDir := filepath.Join(dir, "layouts")
	if fi, err := os.Stat(layoutsDir); err != nil || !fi.IsDir() {
		items = append(items, CheckItem{
			ID:      "theme.layouts." + slug,
			Status:  StatusError,
			Message: fmt.Sprintf("Theme %q is missing layouts/ directory", slug),
			FixHint: "Create layouts/base.html and page templates inside the theme directory.",
		})
	} else {
		for _, req := range []string{"base.html", "archive.html", "single.html", "page.html"} {
			if _, err := os.Stat(filepath.Join(layoutsDir, req)); err != nil {
				status := StatusWarn
				if req == "base.html" {
					status = StatusError
				}
				items = append(items, CheckItem{
					ID:      fmt.Sprintf("theme.layout.%s.%s", slug, req),
					Status:  status,
					Message: fmt.Sprintf("Theme %q is missing layouts/%s", slug, req),
					FixHint: fmt.Sprintf("Add layouts/%s to support standard TypeDock views.", req),
				})
			}
		}
	}

	if len(items) == 0 {
		items = append(items, CheckItem{
			ID:      "theme.valid." + slug,
			Status:  StatusOK,
			Message: fmt.Sprintf("Theme %q (v%s) passed validation", slug, m.Version),
		})
	}
	return items
}

// ValidatePluginDir statically validates a JS drop-in plugin directory's plugin.json and entrypoint.
func ValidatePluginDir(dir string) []CheckItem {
	slug := filepath.Base(filepath.Clean(dir))
	m, err := plugin.LoadManifest(dir)
	if err != nil {
		return []CheckItem{{
			ID:      "plugin.manifest." + slug,
			Status:  StatusError,
			Message: fmt.Sprintf("Plugin %q manifest validation failed: %v", slug, err),
			FixHint: "Fix plugin.json against schemas/plugin.schema.json.",
		}}
	}
	var items []CheckItem
	entryPath := filepath.Join(dir, filepath.FromSlash(m.Entry))
	if fi, err := os.Stat(entryPath); err != nil || fi.IsDir() {
		items = append(items, CheckItem{
			ID:      "plugin.entry." + m.Slug,
			Status:  StatusError,
			Message: fmt.Sprintf("Plugin %q entry file %q does not exist", m.Slug, m.Entry),
			FixHint: fmt.Sprintf("Create %q or update \"entry\" in plugin.json.", m.Entry),
		})
	}
	for _, mig := range m.Migrations {
		migPath := filepath.Join(dir, filepath.FromSlash(mig))
		if fi, err := os.Stat(migPath); err != nil || fi.IsDir() {
			items = append(items, CheckItem{
				ID:      "plugin.migration." + m.Slug,
				Status:  StatusError,
				Message: fmt.Sprintf("Plugin %q migration file %q does not exist", m.Slug, mig),
				FixHint: "Verify all paths listed in plugin.json \"migrations\" exist.",
			})
		}
	}
	if len(items) == 0 {
		items = append(items, CheckItem{
			ID:      "plugin.valid." + m.Slug,
			Status:  StatusOK,
			Message: fmt.Sprintf("Plugin %q (v%s) passed validation", m.Slug, m.Version),
		})
	}
	return items
}

func inspectTiptapDocument(rawBody string) (missingAlt int, links []string) {
	rawBody = strings.TrimSpace(rawBody)
	if rawBody == "" || !strings.HasPrefix(rawBody, "{") {
		return 0, nil
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(rawBody), &root); err != nil {
		return 0, nil
	}
	var walk func(node any)
	walk = func(node any) {
		m, ok := node.(map[string]any)
		if !ok {
			return
		}
		nodeType, _ := m["type"].(string)
		if nodeType == "image" {
			attrs, _ := m["attrs"].(map[string]any)
			alt, _ := attrs["alt"].(string)
			if strings.TrimSpace(alt) == "" {
				missingAlt++
			}
		}
		if marks, ok := m["marks"].([]any); ok {
			for _, rawMark := range marks {
				mark, ok := rawMark.(map[string]any)
				if !ok {
					continue
				}
				if mt, _ := mark["type"].(string); mt == "link" {
					attrs, _ := mark["attrs"].(map[string]any)
					if href, _ := attrs["href"].(string); strings.TrimSpace(href) != "" {
						links = append(links, strings.TrimSpace(href))
					}
				}
			}
		}
		if children, ok := m["content"].([]any); ok {
			for _, ch := range children {
				walk(ch)
			}
		}
	}
	walk(root)
	return missingAlt, links
}

func normalizeInternalHref(href string) string {
	href = strings.TrimSpace(href)
	if !strings.HasPrefix(href, "/") || strings.HasPrefix(href, "//") {
		return ""
	}
	if i := strings.IndexAny(href, "?#"); i >= 0 {
		href = href[:i]
	}
	if href == "" {
		return ""
	}
	if href != "/" {
		href = strings.TrimRight(href, "/")
	}
	// Skip static asset and plugin/admin routes.
	for _, skip := range []string{"/uploads/", "/themes/", "/plugins/", "/admin", "/api/"} {
		if strings.HasPrefix(href, skip) {
			return ""
		}
	}
	return href
}

func isKnownInternalPath(target string, known map[string]bool, mountPrefixes []string) bool {
	if known[target] {
		return true
	}
	if strings.HasSuffix(target, ".md") {
		base := strings.TrimSuffix(target, ".md")
		if known[base] {
			return true
		}
	}
	for _, mp := range mountPrefixes {
		if target == mp || strings.HasPrefix(target, mp+"/") {
			return true
		}
	}
	return false
}

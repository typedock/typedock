package admin

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/embed"
)

func (h *Handler) registerEmbedRoutes(
	mux *http.ServeMux,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/embeds", requirePerm("embeds:manage", h.handleEmbedsIndex))
	mux.Handle("POST /admin/embeds/templates/upload", requirePerm("settings:manage", h.handleEmbedTemplateUpload))
	mux.Handle("POST /admin/embeds/templates/{slug}/replace", requirePerm("settings:manage", h.handleEmbedTemplateReplace))
	mux.Handle("POST /admin/embeds/templates/{slug}/rollback", requirePerm("settings:manage", h.handleEmbedTemplateRollback))
	mux.Handle("POST /admin/embeds/templates/{slug}/restore-bundled", requirePerm("settings:manage", h.handleEmbedTemplateRestoreBundled))
	mux.Handle("GET /admin/embeds/new", requirePerm("embeds:manage", h.handleEmbedNew))
	mux.Handle("POST /admin/embeds", requirePerm("embeds:manage", h.handleEmbedCreate))
	mux.Handle("POST /admin/embeds/clear-cache", requirePerm("embeds:manage", h.handleEmbedsClearAllCache))
	mux.Handle("GET /admin/embeds/{id}/edit", requirePerm("embeds:manage", h.handleEmbedEdit))
	mux.Handle("POST /admin/embeds/{id}", requirePerm("embeds:manage", h.handleEmbedUpdate))
	mux.Handle("POST /admin/embeds/{id}/clear-cache", requirePerm("embeds:manage", h.handleEmbedClearCache))
	mux.Handle("POST /admin/embeds/{id}/delete", requirePerm("embeds:manage", h.handleEmbedDelete))
}

func (h *Handler) embedPublicOriginAndBase(r *http.Request) (origin, basePath string) {
	basePath = core.BasePath(r.Context())
	if h.Config != nil && strings.TrimSpace(h.Config.AppURL) != "" {
		raw := strings.TrimRight(strings.TrimSpace(h.Config.AppURL), "/")
		if basePath != "" && strings.HasSuffix(raw, basePath) {
			raw = strings.TrimSuffix(raw, basePath)
		}
		if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
			return strings.TrimRight(raw, "/"), basePath
		}
	}
	scheme := "http"
	if core.IsHTTPS(r) {
		scheme = "https"
	}
	if host := strings.TrimSpace(r.Host); host != "" {
		return scheme + "://" + host, basePath
	}
	return "", basePath
}

func (h *Handler) buildEmbedSnippet(r *http.Request, slug string) (snippet, scriptURL, iframeURL string) {
	origin, basePath := h.embedPublicOriginAndBase(r)
	prefix := origin + basePath
	scriptURL = prefix + "/embeds/typedock-embed.js"
	iframeURL = prefix + "/embeds/" + slug + "/iframe"
	snippet = fmt.Sprintf("<div data-typedock-embed=\"%s\"></div>\n<script src=\"%s\" async></script>", slug, scriptURL)
	return snippet, scriptURL, iframeURL
}

func (h *Handler) activeThemeHasEmbedsCSS() (themeName string, hasCSS bool) {
	if h.ThemeLoader == nil {
		return "", false
	}
	m, err := h.ThemeLoader.Active()
	if err != nil || m == nil {
		return "", false
	}
	themeName = m.Name
	for _, rel := range []string{filepath.Join("assets", "embeds.css"), "embeds.css"} {
		if _, err := os.Stat(filepath.Join(m.Dir, rel)); err == nil {
			return themeName, true
		}
	}
	return themeName, false
}

func (h *Handler) handleEmbedsIndex(w http.ResponseWriter, r *http.Request) {
	var embedsList []*embed.Embed
	if h.Embeds != nil {
		embedsList, _ = h.Embeds.List()
	}
	var templates []*embed.Manifest
	if h.EmbedLoader != nil {
		templates, _ = h.EmbedLoader.List()
	}

	tplNameBySlug := map[string]string{}
	for _, m := range templates {
		tplNameBySlug[m.Slug] = m.Name
	}

	rows := make([]map[string]any, 0, len(embedsList))
	for _, e := range embedsList {
		snippet, _, iframeURL := h.buildEmbedSnippet(r, e.Slug)
		tplLabel := tplNameBySlug[e.Template]
		if tplLabel == "" {
			tplLabel = e.Template
		}
		rows = append(rows, map[string]any{
			"Embed":         e,
			"TemplateLabel": tplLabel,
			"Snippet":       snippet,
			"IframeURL":     iframeURL,
			"CacheMinutes":  e.CacheTTLSeconds / 60,
		})
	}

	pkgManaged := h.usesPackageStore()
	canUploadTemplates := false
	if u := auth.CurrentUser(r.Context()); auth.Can(u, "settings:manage") {
		canUploadTemplates = pkgManaged
		if !pkgManaged && h.Config != nil {
			canUploadTemplates = core.CheckDirWritable(h.Config.EmbedsDir)
		}
	}
	h.render(w, r, "embeds_index.html", "embeds", map[string]any{
		"embed_rows":           rows,
		"templates":            templates,
		"stateless":            pkgManaged,
		"can_upload_templates": canUploadTemplates,
	})
}

func (h *Handler) renderEmbedForm(w http.ResponseWriter, r *http.Request, e *embed.Embed, isNew bool) {
	var templates []*embed.Manifest
	if h.EmbedLoader != nil {
		templates, _ = h.EmbedLoader.List()
	}
	var categories []*content.Category
	if h.Categories != nil {
		categories, _ = h.Categories.List()
	}
	var tags []*content.Tag
	if h.Tags != nil {
		tags, _ = h.Tags.List()
	}
	var pages []*content.Post
	if h.Posts != nil {
		pages, _, _ = h.Posts.List(content.PostFilter{
			PostType: "page",
			Status:   "published",
			Limit:    200,
		})
	}

	if !isNew && e != nil {
		if e.Template != "" {
			found := false
			for _, tpl := range templates {
				if tpl.Slug == e.Template {
					found = true
					break
				}
			}
			if !found {
				templates = append([]*embed.Manifest{{
					Slug: e.Template,
					Name: e.Template + " (Current)",
				}}, templates...)
			}
		}
		if e.SourceConfig.CategorySlug != "" {
			found := false
			for _, cat := range categories {
				if cat.Slug == e.SourceConfig.CategorySlug {
					found = true
					break
				}
			}
			if !found {
				categories = append([]*content.Category{{
					Slug: e.SourceConfig.CategorySlug,
					Name: e.SourceConfig.CategorySlug + " (Current)",
				}}, categories...)
			}
		}
		if e.SourceConfig.TagSlug != "" {
			found := false
			for _, tg := range tags {
				if tg.Slug == e.SourceConfig.TagSlug {
					found = true
					break
				}
			}
			if !found {
				tags = append([]*content.Tag{{
					Slug: e.SourceConfig.TagSlug,
					Name: e.SourceConfig.TagSlug + " (Current)",
				}}, tags...)
			}
		}
		if e.SourceConfig.ParentID != "" {
			found := false
			for _, pg := range pages {
				if pg.ID == e.SourceConfig.ParentID {
					found = true
					break
				}
			}
			if !found {
				if curParent, perr := h.Posts.GetByID(e.SourceConfig.ParentID); perr == nil && curParent != nil {
					pages = append([]*content.Post{curParent}, pages...)
				} else {
					pages = append([]*content.Post{{
						ID:    e.SourceConfig.ParentID,
						Title: e.SourceConfig.ParentID + " (Current)",
					}}, pages...)
				}
			}
		}
	}

	snippet, scriptURL, iframeURL := "", "", ""
	previewURL := ""
	if !isNew && e != nil && e.Slug != "" {
		snippet, scriptURL, iframeURL = h.buildEmbedSnippet(r, e.Slug)
		previewURL = core.URL(r.Context(), "/embeds/"+e.Slug+"/iframe?preview=1&eid=admin-preview")
	}

	themeName, themeHasEmbedsCSS := h.activeThemeHasEmbedsCSS()

	h.render(w, r, "embeds_edit.html", "embeds", map[string]any{
		"is_new":               isNew,
		"embed":                e,
		"show_date":            e.StyleConfig.ShowDateEnabled(),
		"show_category":        e.StyleConfig.ShowCategoryEnabled(),
		"show_excerpt":         e.StyleConfig.ShowExcerptEnabled(),
		"templates":            templates,
		"source_types":         embed.SupportedSourceTypes(),
		"categories":           categories,
		"tags":                 tags,
		"pages":                pages,
		"snippet":              snippet,
		"script_url":           scriptURL,
		"iframe_url":           iframeURL,
		"preview_url":          previewURL,
		"active_theme_name":    themeName,
		"theme_has_embeds_css": themeHasEmbedsCSS,
	})
}

func (h *Handler) handleEmbedNew(w http.ResponseWriter, r *http.Request) {
	showDate := true
	showCat := true
	showExcerpt := false
	def := &embed.Embed{
		Template:        "text-list",
		SourceType:      "posts",
		SourceConfig:    embed.SourceConfig{Count: embed.DefaultCount},
		StyleConfig:     embed.StyleConfig{ShowDate: &showDate, ShowCategory: &showCat, ShowExcerpt: &showExcerpt},
		InheritThemeCSS: true,
		AllowedOrigins:  "*",
		CacheTTLSeconds: embed.DefaultCacheTTL,
		Status:          "active",
	}
	h.renderEmbedForm(w, r, def, true)
}

func (h *Handler) handleEmbedEdit(w http.ResponseWriter, r *http.Request) {
	if h.Embeds == nil {
		http.NotFound(w, r)
		return
	}
	e, err := h.Embeds.GetByID(r.PathValue("id"))
	if err != nil || e == nil {
		setFlash(w, r, "error", "Embed not found.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	h.renderEmbedForm(w, r, e, false)
}

func parseEmbedFormInput(r *http.Request) embed.EmbedInput {
	count, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("count")))
	if count <= 0 {
		count = embed.DefaultCount
	}
	ttlRaw := strings.TrimSpace(r.FormValue("cache_ttl_seconds"))
	ttl := embed.DefaultCacheTTL
	if ttlRaw != "" {
		if parsed, err := strconv.Atoi(ttlRaw); err == nil && parsed >= 0 {
			ttl = parsed
		}
	}

	showDate := r.FormValue("show_date") == "1"
	showCategory := r.FormValue("show_category") == "1"
	showExcerpt := r.FormValue("show_excerpt") == "1"

	return embed.EmbedInput{
		Name:       strings.TrimSpace(r.FormValue("name")),
		Slug:       strings.TrimSpace(r.FormValue("slug")),
		Template:   strings.TrimSpace(r.FormValue("template")),
		SourceType: strings.TrimSpace(r.FormValue("source_type")),
		SourceConfig: embed.SourceConfig{
			Count:        count,
			CategorySlug: strings.TrimSpace(r.FormValue("category_slug")),
			TagSlug:      strings.TrimSpace(r.FormValue("tag_slug")),
			ParentID:     strings.TrimSpace(r.FormValue("parent_id")),
		},
		StyleConfig: embed.StyleConfig{
			AccentColor:  strings.TrimSpace(r.FormValue("accent_color")),
			TextColor:    strings.TrimSpace(r.FormValue("text_color")),
			MutedColor:   strings.TrimSpace(r.FormValue("muted_color")),
			BgColor:      strings.TrimSpace(r.FormValue("bg_color")),
			CardBgColor:  strings.TrimSpace(r.FormValue("card_bg_color")),
			BorderColor:  strings.TrimSpace(r.FormValue("border_color")),
			BorderRadius: strings.TrimSpace(r.FormValue("border_radius")),
			FontFamily:   strings.TrimSpace(r.FormValue("font_family")),
			ShowDate:     &showDate,
			ShowCategory: &showCategory,
			ShowExcerpt:  &showExcerpt,
		},
		CustomCSS:       r.FormValue("custom_css"),
		InheritThemeCSS: r.FormValue("inherit_theme_css") == "1",
		AllowedOrigins:  strings.TrimSpace(r.FormValue("allowed_origins")),
		CacheTTLSeconds: ttl,
		Status:          strings.TrimSpace(r.FormValue("status")),
	}
}

func (h *Handler) handleEmbedCreate(w http.ResponseWriter, r *http.Request) {
	if h.Embeds == nil {
		setFlash(w, r, "error", "Embeds service is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	in := parseEmbedFormInput(r)
	created, err := h.Embeds.Create(in)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Failed to create embed: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds/new"), http.StatusFound)
		return
	}
	setFlash(w, r, "success", fmt.Sprintf("Embed %q created (/embeds/%s/iframe).", created.Name, created.Slug))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds/"+created.ID+"/edit"), http.StatusFound)
}

func (h *Handler) handleEmbedUpdate(w http.ResponseWriter, r *http.Request) {
	if h.Embeds == nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	id := r.PathValue("id")
	in := parseEmbedFormInput(r)
	updated, err := h.Embeds.Update(id, in)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Failed to update embed: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds/"+id+"/edit"), http.StatusFound)
		return
	}
	setFlash(w, r, "success", fmt.Sprintf("Embed %q updated and cache refreshed.", updated.Name))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds/"+updated.ID+"/edit"), http.StatusFound)
}

func (h *Handler) handleEmbedClearCache(w http.ResponseWriter, r *http.Request) {
	if h.Embeds != nil {
		h.Embeds.ClearCache()
	}
	setFlash(w, r, "success", "Embed cache cleared.")
	if ref := r.FormValue("redirect"); strings.HasPrefix(ref, "/admin/embeds") {
		http.Redirect(w, r, core.URL(r.Context(), ref), http.StatusFound)
		return
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
}

func (h *Handler) handleEmbedsClearAllCache(w http.ResponseWriter, r *http.Request) {
	if h.Embeds != nil {
		h.Embeds.ClearCache()
	}
	setFlash(w, r, "success", "All embed caches cleared.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
}

func (h *Handler) handleEmbedDelete(w http.ResponseWriter, r *http.Request) {
	if h.Embeds == nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
		return
	}
	id := r.PathValue("id")
	if err := h.Embeds.Delete(id); err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Delete failed: %v", err))
	} else {
		setFlash(w, r, "success", "Embed deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/embeds"), http.StatusFound)
}

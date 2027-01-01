package frontend

import (
	"fmt"
	"html"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/reader"
	"github.com/typedock/typedock/internal/search"
	"github.com/typedock/typedock/internal/seo"
	"github.com/typedock/typedock/internal/theme"
)

// Handler serves all public frontend routes and safe static assets.
type Handler struct {
	Config       *core.Config
	DB           *db.DB
	Site         *content.SiteService
	Posts        *content.PostService
	Categories   *content.CategoryService
	Tags         *content.TagService
	Users        *auth.Service
	Media        *media.Service
	PkgStore     *pkgstore.Store
	SyncPackages func(force bool)
	Engine       *theme.Engine
	Components   *component.Renderer
	SEO          *seo.Service
	External     *external.Service
	Reader       *reader.Service
	Search       *search.Service
}

// Register mounts static asset routes and public site routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	// Static assets
	mux.HandleFunc("GET /themes/", h.serveThemeAsset)
	mux.HandleFunc("GET /uploads/", h.serveUpload)
	mux.HandleFunc("HEAD /uploads/", h.serveUpload)
	mux.HandleFunc("GET /assets/", h.servePackageAsset)
	mux.HandleFunc("HEAD /assets/", h.servePackageAsset)
	mux.HandleFunc("GET /admin/dist/", h.serveAdminStatic)
	mux.HandleFunc("GET /admin/assets/", h.serveAdminStatic)
	mux.HandleFunc("GET /favicon.ico", h.serveFavicon)
	mux.HandleFunc("GET /favicon.svg", h.serveFavicon)

	// Dedicated public routes
	mux.HandleFunc("GET /search", h.handleSearch)
	mux.HandleFunc("GET /api/public/search", h.handlePublicSearchAPI)
	mux.HandleFunc("GET /category/{slug}", h.handleCategory)
	mux.HandleFunc("GET /tag/{slug}", h.handleTag)
	mux.HandleFunc("GET /author/{slug}", h.handleAuthor)
	mux.HandleFunc("GET /page/{page}", h.handleHomePaged)

	// Catch-all dispatcher for /, /{postsSlug}, /{postsSlug}/{slug}, /{postsSlug}/{slug}.md, /{pageSlug}, and mounted external sources
	mux.HandleFunc("GET /", h.handleCatchAll)
}

func (h *Handler) handleCatchAll(w http.ResponseWriter, r *http.Request) {
	p := strings.Trim(r.URL.Path, "/")
	if p == "" {
		h.renderHome(w, r, 1)
		return
	}

	siteInfo := h.Site.Info()
	archiveSlug := siteInfo.PostsArchiveSlug
	catMode := siteInfo.PostPermalinkMode == content.PermalinkModeCategory
	parts := strings.Split(p, "/")
	isPostsPrefix := parts[0] == archiveSlug || parts[0] == "posts"

	// In category permalink mode, check published static pages first so a static Hub Page (e.g. /guide)
	// can intentionally override the auto-generated category archive, and nested pages (/a/b) work cleanly.
	if catMode && !isPostsPrefix {
		if h.tryServeStaticPage(w, r, p) {
			return
		}
	}

	// Support both configured posts_archive_slug and legacy "/posts"
	if isPostsPrefix {
		if len(parts) == 1 {
			pageNum := parsePageQuery(r)
			h.renderArchive(w, r, content.PostFilter{
				PostType:  "post",
				Status:    "published",
				YearMonth: strings.TrimSpace(r.URL.Query().Get("month")),
			}, siteInfo.PostsArchiveLabel, siteInfo.Description, "/"+archiveSlug, pageNum)
			return
		}
		if len(parts) == 3 && parts[1] == "page" {
			pageNum, _ := strconv.Atoi(parts[2])
			h.renderArchive(w, r, content.PostFilter{
				PostType: "post",
				Status:   "published",
			}, siteInfo.PostsArchiveLabel, siteInfo.Description, "/"+archiveSlug, pageNum)
			return
		}
		slug := strings.Join(parts[1:], "/")
		if strings.HasSuffix(slug, ".md") {
			h.handlePostMarkdown(w, r, strings.TrimSuffix(slug, ".md"))
			return
		}
		// In category permalink mode, redirect legacy /{posts_slug}/{slug} -> /{category}/{slug} for categorized posts
		if catMode && r.URL.Query().Get("preview") != "1" {
			if post, err := h.Posts.GetBySlugInLocale(i18n.Locale(r.Context()), slug, "post", true); err == nil && post != nil && len(post.Categories) > 0 {
				canon := content.PostPublicPath(post, siteInfo)
				if strings.Trim(canon, "/") != p {
					http.Redirect(w, r, h.publicURL(r, canon), http.StatusMovedPermanently)
					return
				}
			}
		}
		h.handleSinglePost(w, r, slug, "")
		return
	}

	// Category permalink mode routes: /{category}, /{category}/page/{n}, /{category}/{slug}(.md)
	if catMode && h.Categories != nil {
		if cat, err := h.Categories.GetBySlugInLocale(i18n.Locale(r.Context()), parts[0]); err == nil && cat != nil {
			if len(parts) == 1 {
				h.renderArchive(w, r, content.PostFilter{
					PostType:   "post",
					Status:     "published",
					CategoryID: cat.ID,
				}, cat.Name, cat.Description, "/"+content.EncodeSlugPath(cat.Slug), parsePageQuery(r))
				return
			}
			if len(parts) == 3 && parts[1] == "page" {
				pageNum, _ := strconv.Atoi(parts[2])
				h.renderArchive(w, r, content.PostFilter{
					PostType:   "post",
					Status:     "published",
					CategoryID: cat.ID,
				}, cat.Name, cat.Description, "/"+content.EncodeSlugPath(cat.Slug), pageNum)
				return
			}
			slug := strings.Join(parts[1:], "/")
			if strings.HasSuffix(slug, ".md") {
				h.handlePostMarkdown(w, r, strings.TrimSuffix(slug, ".md"))
				return
			}
			h.handleSinglePost(w, r, slug, cat.Slug)
			return
		}
	}

	// Static pages (including nested /parent/child paths)
	if h.tryServeStaticPage(w, r, p) {
		return
	}

	// Mounted External Sources (longest-prefix match; published static pages take exact-match precedence)
	if i18n.Locale(r.Context()) == siteInfo.Language && h.tryServeExternalSource(w, r, "/"+p) {
		return
	}

	if catMode && len(parts) == 2 && h.serveFallbackCategoryPost(w, r, parts[1]) {
		return
	}
	h.renderMissingPath(w, r, p, "")
}

func (h *Handler) isStaticHomePage(p *content.Post, info content.SiteInfo) bool {
	if p == nil || info.HomeMode != "page" || info.HomePageID == "" {
		return false
	}
	if p.ID == info.HomePageID {
		return true
	}
	if p.Locale == info.Language {
		return false
	}
	home, err := h.Posts.GetByID(info.HomePageID)
	return err == nil && home != nil && home.TranslationGroupID == p.TranslationGroupID
}

func (h *Handler) renderStaticHomePage(w http.ResponseWriter, r *http.Request, homePage *content.Post, isPreview bool) {
	rc := h.newRenderContext(r, "home", homePage, nil)
	rc.HomePageID = homePage.ID
	if h.applyReaderGate(w, r, homePage, rc, isPreview) {
		return
	}
	layout := "page.html"
	if strings.TrimSpace(homePage.Template) != "" {
		if custom := h.Engine.ResolveLayout("page", homePage.Template); custom != "page.html" {
			layout = custom
		} else if h.Engine.HasLayout("home.html") {
			layout = "home.html"
		}
	} else if h.Engine.HasLayout("home.html") {
		layout = "home.html"
	}
	h.renderLayout(w, r, layout, map[string]any{
		"body_class":   "home page",
		"page":         h.buildPostView(homePage, rc),
		"preview_mode": isPreview,
	}, rc, http.StatusOK)
}

func (h *Handler) tryServeStaticPage(w http.ResponseWriter, r *http.Request, p string) bool {
	siteInfo := h.Site.Info()
	pagePost, err := h.Posts.GetBySlugInLocale(i18n.Locale(r.Context()), p, "page", true)
	if err != nil && h.fallbackEnabled(r) {
		http.Error(w, core.PublicError(h.Config, "Failed to load page", err), http.StatusInternalServerError)
		return true
	}
	if err == nil && pagePost != nil {
		if h.isStaticHomePage(pagePost, siteInfo) {
			if pu := h.previewUser(r); pu != nil && auth.CanEditContent(pu, pagePost.PostType, pagePost.AuthorID) {
				h.renderStaticHomePage(w, r, pagePost, true)
				return true
			}
			http.Redirect(w, r, h.publicURL(r, "/"), http.StatusMovedPermanently)
			return true
		}
		h.renderSinglePage(w, r, pagePost, false)
		return true
	}
	if pu := h.previewUser(r); pu != nil {
		if cand, cerr := h.Posts.GetBySlugInLocale(i18n.Locale(r.Context()), p, "page", false); cerr == nil && cand != nil && auth.CanEditContent(pu, cand.PostType, cand.AuthorID) {
			if h.isStaticHomePage(cand, siteInfo) {
				h.renderStaticHomePage(w, r, cand, true)
				return true
			}
			h.renderSinglePage(w, r, cand, true)
			return true
		}
	}
	return false
}

func (h *Handler) handleHomePaged(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("page"))
	if err != nil || n < 1 {
		h.render404(w, r)
		return
	}
	h.renderHome(w, r, n)
}

func (h *Handler) renderHome(w http.ResponseWriter, r *http.Request, pageNum int) {
	if h.DB != nil && pageNum == 1 {
		if has, err := h.DB.HasUsers(); err == nil && !has {
			http.Redirect(w, r, core.URL(r.Context(), "/admin/install"), http.StatusFound)
			return
		}
	}
	siteInfo := h.Site.Info()
	rc := h.newRenderContext(r, "home", nil, nil)

	// Static page home mode
	if siteInfo.HomeMode == "page" && siteInfo.HomePageID != "" && pageNum == 1 {
		homePage, err := h.Posts.GetByID(siteInfo.HomePageID)
		if err != nil {
			http.Error(w, core.PublicError(h.Config, "Failed to load homepage", err), http.StatusInternalServerError)
			return
		}
		if homePage != nil {
			if homePage.Locale != rc.Locale {
				pages, _, err := h.Posts.List(content.PostFilter{
					PostType: "page", Locale: rc.Locale, TranslationGroupID: homePage.TranslationGroupID,
					Status: "published", Limit: 1,
				})
				if err != nil {
					http.Error(w, core.PublicError(h.Config, "Failed to load homepage", err), http.StatusInternalServerError)
					return
				}
				if len(pages) == 0 {
					if h.fallbackEnabled(r) && homePage.Locale == siteInfo.Language && homePage.Status == "published" {
						h.renderStaticHomePage(w, r, homePage, false)
						return
					}
					h.renderMissingTranslation(w, r, homePage.TranslationGroupID, true)
					return
				}
				homePage = pages[0]
			}
			pu := h.previewUser(r)
			isPreview := pu != nil && auth.CanEditContent(pu, homePage.PostType, homePage.AuthorID)
			if homePage.Status == "published" || isPreview {
				h.renderStaticHomePage(w, r, homePage, isPreview)
				return
			}
		}
	}

	perPage := siteInfo.PostsPerPage
	offset := (pageNum - 1) * perPage
	posts, total, err := h.Posts.List(content.PostFilter{
		Locale:   i18n.Locale(r.Context()),
		PostType: "post",
		Status:   "published",
		Limit:    perPage,
		Offset:   offset,
	})
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	layout := "archive.html"
	if h.Engine.HasLayout("home.html") {
		layout = "home.html"
	}
	h.renderLayout(w, r, layout, map[string]any{
		"body_class":          "home archive",
		"archive_description": siteInfo.Description,
		"posts":               h.buildPostViews(posts, rc),
		"pagination":          buildPagination(pageNum, perPage, total, rc.URL("/page/"), rc.URL("/")),
	}, rc, http.StatusOK)
}

func (h *Handler) renderArchive(w http.ResponseWriter, r *http.Request, filter content.PostFilter, title, desc, baseURL string, pageNum int) {
	if pageNum < 1 {
		pageNum = 1
	}
	siteInfo := h.Site.Info()
	perPage := siteInfo.PostsPerPage
	filter.Locale = i18n.Locale(r.Context())
	filter.Limit = perPage
	filter.Offset = (pageNum - 1) * perPage

	posts, total, err := h.Posts.List(filter)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	rc := h.newRenderContext(r, "archive", nil, nil)
	h.renderLayout(w, r, "archive.html", map[string]any{
		"body_class":          "archive",
		"archive_title":       title,
		"archive_description": desc,
		"posts":               h.buildPostViews(posts, rc),
		"breadcrumbs": []map[string]any{
			{"label": "Home", "url": rc.URL("/")},
			{"label": title, "url": ""},
		},
		"pagination": buildPaginationQuery(pageNum, perPage, total, rc.URL(baseURL)),
	}, rc, http.StatusOK)
}

func (h *Handler) previewUser(r *http.Request) *auth.User {
	if r.URL.Query().Get("preview") != "1" || h.Users == nil {
		return nil
	}
	u, _, verified, err := h.Users.AuthenticateRequestFull(r)
	if err != nil || u == nil || !verified {
		return nil
	}
	return u
}

func (h *Handler) handleSinglePost(w http.ResponseWriter, r *http.Request, slug string, matchedCatSlug string) {
	isPreview := false
	post, err := h.Posts.GetBySlugInLocale(i18n.Locale(r.Context()), slug, "post", true)
	if err != nil && h.fallbackEnabled(r) {
		http.Error(w, core.PublicError(h.Config, "Failed to load article", err), http.StatusInternalServerError)
		return
	}
	if err != nil || post == nil {
		if pu := h.previewUser(r); pu != nil {
			if cand, cerr := h.Posts.GetBySlugInLocale(i18n.Locale(r.Context()), slug, "post", false); cerr == nil && cand != nil && auth.CanEditContent(pu, cand.PostType, cand.AuthorID) {
				post = cand
				isPreview = true
			}
		}
	}
	if post == nil {
		h.renderMissingPath(w, r, slug, "post")
		return
	}
	siteInfo := h.Site.Info()
	// When accessed via /{cat}/{slug}, verify category matches canonical URL (301 redirect if category changed)
	if matchedCatSlug != "" && !isPreview {
		canon := content.PostPublicPath(post, siteInfo)
		current := "/" + content.EncodeSlugPath(matchedCatSlug) + "/" + content.EncodeSlugPath(post.Slug)
		if canon != current {
			http.Redirect(w, r, h.publicURL(r, canon), http.StatusMovedPermanently)
			return
		}
	}

	h.renderSinglePost(w, r, post, isPreview)
}

func (h *Handler) renderSinglePost(w http.ResponseWriter, r *http.Request, post *content.Post, isPreview bool) {
	siteInfo := h.Site.Info()
	rc := h.newRenderContext(r, "post", post, nil)
	if h.applyReaderGate(w, r, post, rc, isPreview) {
		return
	}
	crumbs := []map[string]any{
		{"label": "Home", "url": rc.URL("/")},
	}
	if siteInfo.PostPermalinkMode == content.PermalinkModeCategory && len(post.Categories) > 0 && post.Categories[0] != nil {
		cat := post.Categories[0]
		crumbs = append(crumbs, map[string]any{
			"label": cat.Name,
			"url":   rc.URLForLocale(post.Locale, content.CategoryPublicPath(cat.Slug, siteInfo)),
		})
	} else {
		crumbs = append(crumbs, map[string]any{
			"label": siteInfo.PostsArchiveLabel,
			"url":   rc.URL("/" + siteInfo.PostsArchiveSlug),
		})
	}
	crumbs = append(crumbs, map[string]any{"label": post.Title, "url": ""})

	layout := h.Engine.ResolveLayout("post", post.Template)
	h.renderLayout(w, r, layout, map[string]any{
		"body_class":   "single single-post",
		"post":         h.buildPostView(post, rc),
		"preview_mode": isPreview,
		"breadcrumbs":  crumbs,
	}, rc, http.StatusOK)
}

func (h *Handler) handlePostMarkdown(w http.ResponseWriter, r *http.Request, slug string) {
	post, err := h.Posts.GetBySlugInLocale(i18n.Locale(r.Context()), slug, "post", true)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if post != nil {
		h.renderPostMarkdown(w, r, post, false)
		return
	}
	if h.servePostFallback(w, r, slug, true) {
		return
	}
	http.NotFound(w, r)
}

func (h *Handler) renderPostMarkdown(w http.ResponseWriter, r *http.Request, post *content.Post, isFallback bool) {
	allowGated := !post.HasReaderGate
	if post.HasReaderGate {
		r = h.readerRequest(r)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Cookie")
		if h.Reader != nil {
			readerCtx, redirected := h.Reader.Resolve(w, r)
			if redirected {
				return
			}
			if gateParams, ok := content.ExtractReaderGateParams(post.Body); ok {
				dec := h.Reader.EvaluateGate(post, gateParams, readerCtx)
				allowGated = dec.Authorized
				if dec.Authorized {
					h.Reader.EmitViewed(r, post, readerCtx)
				}
			}
		}
	}
	if isFallback {
		w.Header().Set("Content-Language", post.Locale)
		path := content.PostPublicPath(post, h.Site.Info()) + ".md"
		canonical := core.URL(r.Context(), path)
		if h.SEO != nil {
			canonical = h.SEO.AbsoluteURL(r, path)
		}
		w.Header().Set("Link", "<"+canonical+">; rel=\"canonical\"")
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	var renderComponent content.ComponentMarkdownFunc
	if h.Components != nil {
		rc := h.newRenderContext(r, post.PostType, post, nil)
		rc.AllowGated = allowGated
		renderComponent = func(compType string, params map[string]any) (string, error) {
			return h.Components.RenderMarkdown(compType, params, rc)
		}
	}
	if _, err := w.Write([]byte(content.RenderPostMarkdownWithOptions(post, allowGated, renderComponent))); err != nil {
		slog.Debug("write post markdown failed", "err", err)
	}
}

func (h *Handler) renderSinglePage(w http.ResponseWriter, r *http.Request, pagePost *content.Post, isPreview bool) {
	rc := h.newRenderContext(r, "page", pagePost, nil)
	if h.applyReaderGate(w, r, pagePost, rc, isPreview) {
		return
	}
	ancestors := h.Posts.PageAncestors(pagePost)
	crumbs := []map[string]any{
		{"label": "Home", "url": rc.URL("/")},
	}
	for _, anc := range ancestors {
		if rc.PostPath(anc) == "/" {
			continue
		}
		crumbs = append(crumbs, map[string]any{
			"label": anc.Title,
			"url":   rc.PostURL(anc),
		})
	}
	crumbs = append(crumbs, map[string]any{"label": pagePost.Title, "url": ""})

	// Inherit nearest ancestor's custom template when this page uses the default template.
	effectiveTpl := strings.TrimSpace(pagePost.Template)
	if effectiveTpl == "" {
		for i := len(ancestors) - 1; i >= 0; i-- {
			if t := strings.TrimSpace(ancestors[i].Template); t != "" {
				effectiveTpl = t
				break
			}
		}
	}
	layout := h.Engine.ResolveLayout("page", effectiveTpl)
	bodyClass := "page"
	if layout != "page.html" {
		bodyClass += " page-template-" + strings.TrimSuffix(layout, ".html")
	}

	h.renderLayout(w, r, layout, map[string]any{
		"body_class":   bodyClass,
		"page":         h.buildPostView(pagePost, rc),
		"preview_mode": isPreview,
		"breadcrumbs":  crumbs,
	}, rc, http.StatusOK)
}

func (h *Handler) handleCategory(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	cat, err := h.Categories.GetBySlugInLocale(i18n.Locale(r.Context()), slug)
	if err != nil || cat == nil {
		h.render404(w, r)
		return
	}
	h.renderArchive(w, r, content.PostFilter{
		PostType:   "post",
		Status:     "published",
		CategoryID: cat.ID,
	}, "Category: "+cat.Name, cat.Description, "/category/"+content.EncodeSlugPath(cat.Slug), parsePageQuery(r))
}

func (h *Handler) handleTag(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	tag, err := h.Tags.GetBySlugInLocale(i18n.Locale(r.Context()), slug)
	if err != nil || tag == nil {
		h.render404(w, r)
		return
	}
	h.renderArchive(w, r, content.PostFilter{
		PostType: "post",
		Status:   "published",
		TagID:    tag.ID,
	}, "#"+tag.Name, "", "/tag/"+content.EncodeSlugPath(tag.Slug), parsePageQuery(r))
}

func (h *Handler) handleAuthor(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	author, err := h.Users.GetUserBySlug(slug)
	if err != nil || author == nil {
		h.render404(w, r)
		return
	}
	siteInfo := h.Site.Info()
	pageNum := parsePageQuery(r)
	perPage := siteInfo.PostsPerPage
	posts, total, err := h.Posts.List(content.PostFilter{
		Locale:   i18n.Locale(r.Context()),
		PostType: "post",
		Status:   "published",
		AuthorID: author.ID,
		Limit:    perPage,
		Offset:   (pageNum - 1) * perPage,
	})
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	rc := h.newRenderContext(r, "author", nil, author)
	h.renderLayout(w, r, "author.html", map[string]any{
		"body_class": "archive author",
		"author": map[string]any{
			"name":        author.EffectiveName(),
			"slug":        author.Slug,
			"bio":         author.Bio,
			"website_url": core.SanitizeSafeURL(author.WebsiteURL, false),
			"avatar_url":  author.AvatarPath,
		},
		"posts":      h.buildPostViews(posts, rc),
		"pagination": buildPaginationQuery(pageNum, perPage, total, rc.URL("/author/"+content.EncodeSlugPath(author.Slug))),
	}, rc, http.StatusOK)
}

func (h *Handler) render404(w http.ResponseWriter, r *http.Request) {
	rc := h.newRenderContext(r, "404", nil, nil)
	h.renderLayout(w, r, "404.html", map[string]any{"body_class": "error-404"}, rc, http.StatusNotFound)
}

func (h *Handler) renderLayout(w http.ResponseWriter, r *http.Request, layout string, data map[string]any, rc *component.RenderContext, status int) {
	if data == nil {
		data = map[string]any{}
	}
	rc.Locales = h.localeLinks(rc)
	data["locales"] = rc.Locales
	data["is_fallback"] = rc.FallbackFrom != ""
	data["fallback_from"] = rc.FallbackFrom
	if rc.FallbackFrom != "" {
		data["fallback_url"] = rc.PostURL(rc.Post)
		data["fallback_dir"] = i18n.Dir(rc.FallbackFrom)
	}
	if h.SEO != nil {
		titleOv, _ := data["archive_title"].(string)
		descOv, _ := data["archive_description"].(string)
		var crumbs []seo.Breadcrumb
		if rawCrumbs, ok := data["breadcrumbs"].([]map[string]any); ok {
			for _, c := range rawCrumbs {
				lbl, _ := c["label"].(string)
				u, _ := c["url"].(string)
				if u != "" {
					u = h.SEO.AbsoluteURL(r, u)
				}
				crumbs = append(crumbs, seo.Breadcrumb{Label: lbl, URL: u})
			}
		}
		meta := h.SEO.BuildMeta(r, rc.PageType, rc.Post, titleOv, descOv, crumbs)
		if rc.FallbackFrom != "" {
			meta.Canonical = h.SEO.AbsoluteURL(r, rc.PostURL(rc.Post))
			meta.Locale = rc.FallbackFrom
		} else if status == http.StatusOK && r.URL.Query().Get("preview") != "1" && !strings.Contains(strings.ToLower(meta.Robots), "noindex") {
			for _, link := range rc.Locales {
				if !link.Indexable {
					continue
				}
				href := h.SEO.AbsoluteURL(r, link.URL)
				meta.Alternates = append(meta.Alternates, seo.Alternate{Locale: link.Code, URL: href})
				if link.Code == rc.DefaultLocale {
					meta.Alternates = append(meta.Alternates, seo.Alternate{Locale: "x-default", URL: href})
				}
			}
		}
		if rc != nil && len(rc.JSONLD) > 0 && rc.Post != nil {
			meta.ExtraGraph = rc.JSONLD
		}
		data["seo"] = meta.TemplateMap()
		data["seo_head"] = h.SEO.RenderHeadHTML(meta)
	}
	if h.SyncPackages != nil {
		isPreviewReq := r != nil && r.URL != nil && r.URL.Query().Get("preview") == "1"
		h.SyncPackages(isPreviewReq)
	}
	out, err := h.Engine.RenderLayout(layout, data, h.Components, rc)
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Failed to render page", err), http.StatusInternalServerError)
		return
	}
	bp := ""
	if rc != nil {
		bp = rc.BasePath
	}
	mediaBaseURL := ""
	if h.Config != nil {
		mediaBaseURL = h.Config.MediaBaseURL
	}
	if mediaBaseURL != "" {
		out = content.RewriteMediaURLs(out, mediaBaseURL, bp)
	}
	out = h.enhanceRenderedMediaImages(out, mediaBaseURL, bp)
	if isPreview, _ := data["preview_mode"].(bool); isPreview && rc != nil && rc.Post != nil {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Cache-Control", "no-store")
		editURL := html.EscapeString(core.URL(r.Context(), "/admin/posts/"+rc.Post.ID+"/edit"))
		statusBadge := html.EscapeString(strings.ToUpper(rc.Post.Status))
		banner := fmt.Sprintf(`<div id="td-preview-banner" style="position:fixed;bottom:16px;right:16px;z-index:99999;background:#0f172a;color:#f8fafc;padding:10px 16px;border-radius:10px;box-shadow:0 10px 25px rgba(15,23,42,.35);display:flex;align-items:center;gap:12px;font-family:system-ui,-apple-system,sans-serif;font-size:13px"><span style="background:#f59e0b;color:#0f172a;font-weight:700;padding:2px 8px;border-radius:999px;font-size:11px">%s PREVIEW</span><span>Visible only to logged-in editors</span><a href="%s" style="color:#38bdf8;text-decoration:none;font-weight:600">&larr; Back to Editor</a></div>`, statusBadge, editURL)
		if idx := strings.LastIndex(strings.ToLower(out), "</body>"); idx >= 0 {
			out = out[:idx] + banner + out[idx:]
		} else {
			out += banner
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(out))
}

func (h *Handler) newRenderContext(r *http.Request, pageType string, post *content.Post, author *auth.User) *component.RenderContext {
	siteInfo := h.Site.Info()
	locale := i18n.Locale(r.Context())
	if locale == "" {
		locale = siteInfo.Language
	}
	fallbackFrom := ""
	if post != nil && post.Locale == siteInfo.Language && post.Locale != locale {
		fallbackFrom = post.Locale
	}
	return &component.RenderContext{
		PageType:          pageType,
		Locale:            locale,
		DefaultLocale:     siteInfo.Language,
		FallbackFrom:      fallbackFrom,
		Post:              post,
		Author:            author,
		Origin:            core.RequestOrigin(r),
		BasePath:          core.BasePath(r.Context()),
		PostsArchiveSlug:  siteInfo.PostsArchiveSlug,
		PostPermalinkMode: siteInfo.PostPermalinkMode,
		HomeMode:          siteInfo.HomeMode,
		HomePageID:        siteInfo.HomePageID,
		CurrentPath:       r.URL.Path,
		Query:             strings.TrimSpace(r.URL.Query().Get("q")),
		Request:           r,
	}
}

// applyReaderGate enforces reader_gate policies on a post or page, sets private cache headers,
// emits reader.viewed when authorized, and returns true if a clean redirect response was written.
func (h *Handler) applyReaderGate(w http.ResponseWriter, r *http.Request, post *content.Post, rc *component.RenderContext, isPreview bool) bool {
	if post == nil || !post.HasReaderGate {
		return false
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")
	if isPreview {
		rc.AllowGated = true
		return false
	}
	if h.Reader == nil {
		return false
	}
	r = h.readerRequest(r)
	rc.Request = r
	readerCtx, redirected := h.Reader.Resolve(w, r)
	if redirected {
		return true
	}
	gateParams, ok := content.ExtractReaderGateParams(post.Body)
	if !ok {
		return false
	}
	dec := h.Reader.EvaluateGate(post, gateParams, readerCtx)
	rc.AllowGated = dec.Authorized
	if dec.Authorized {
		h.Reader.EmitViewed(r, post, readerCtx)
	}
	return false
}

func (h *Handler) buildPostView(p *content.Post, rc *component.RenderContext) map[string]any {
	tiptap := content.NewTiptapRenderer(func(compType string, params map[string]any) (string, error) {
		return h.Components.Render(compType, params, rc)
	})
	if h.Site != nil {
		tiptap.ExtraEmbedHosts = content.ParseEmbedAllowedHosts(h.Site.Info().EmbedAllowedHosts)
	}
	if rc != nil {
		tiptap.AllowGated = rc.AllowGated
	}
	renderedBody := tiptap.Render(p.Body, p.BodyMarkdown)

	pubDate := p.PublishedAt
	if pubDate == "" {
		pubDate = p.CreatedAt
	}
	shortDate := pubDate
	if len(shortDate) >= 10 {
		shortDate = shortDate[:10]
	}

	postURL := rc.PostURL(p)

	var authorURL string
	if p.AuthorSlug != "" {
		authorURL = rc.URL("/author/" + content.EncodeSlugPath(p.AuthorSlug))
	}

	thumb := p.OGImageURL
	if thumb != "" && strings.HasPrefix(thumb, "/") {
		thumb = rc.URL(thumb)
	}

	cats := make([]map[string]any, 0, len(p.Categories))
	for _, c := range p.Categories {
		cats = append(cats, map[string]any{
			"name": c.Name,
			"slug": c.Slug,
			"url":  rc.CategoryURL(c.Slug),
		})
	}
	tags := make([]map[string]any, 0, len(p.Tags))
	for _, t := range p.Tags {
		tags = append(tags, map[string]any{
			"name": t.Name,
			"slug": t.Slug,
			"url":  rc.URL("/tag/" + content.EncodeSlugPath(t.Slug)),
		})
	}

	return map[string]any{
		"id":               p.ID,
		"title":            p.Title,
		"slug":             p.Slug,
		"post_type":        p.PostType,
		"excerpt":          p.Excerpt,
		"body_text":        content.PlainTextFromPost(p.Body, p.BodyMarkdown),
		"rendered_body":    renderedBody,
		"published_at":     pubDate,
		"date":             shortDate,
		"author_name":      p.AuthorName,
		"author_slug":      p.AuthorSlug,
		"author_url":       authorURL,
		"thumbnail":        thumb,
		"url":              postURL,
		"markdown_url":     postURL + ".md",
		"seo_title":        p.SEOTitle,
		"meta_description": p.MetaDescription,
		"categories":       cats,
		"tags":             tags,
	}
}

func (h *Handler) enhanceRenderedMediaImages(rawHTML, mediaBaseURL, basePath string) string {
	if h.Media == nil || !strings.Contains(rawHTML, "/uploads/") {
		return rawHTML
	}
	rels := content.ExtractUploadImagePaths(rawHTML, mediaBaseURL, basePath)
	if len(rels) == 0 {
		return rawHTML
	}
	items, err := h.Media.FindByRelPaths(rels, basePath)
	if err != nil || len(items) == 0 {
		return rawHTML
	}
	metaMap := make(map[string]content.MediaImageMeta, len(items))
	for rel, it := range items {
		if it == nil || (len(it.Variants) == 0 && (it.Width <= 0 || it.Height <= 0)) {
			continue
		}
		m := content.MediaImageMeta{
			Width:  it.Width,
			Height: it.Height,
		}
		if len(it.Variants) > 0 {
			m.Variants = make([]content.MediaImageVariant, 0, len(it.Variants))
			for _, v := range it.Variants {
				if v.URL != "" && v.Width > 0 {
					m.Variants = append(m.Variants, content.MediaImageVariant{
						URL:    v.URL,
						Width:  v.Width,
						Height: v.Height,
					})
				}
			}
		}
		metaMap[rel] = m
	}
	if len(metaMap) == 0 {
		return rawHTML
	}
	return content.EnhanceMediaImages(rawHTML, mediaBaseURL, basePath, metaMap)
}

func (h *Handler) buildPostViews(posts []*content.Post, rc *component.RenderContext) []map[string]any {
	bp := ""
	if rc != nil {
		bp = rc.BasePath
	}
	mediaBaseURL := ""
	if h.Config != nil {
		mediaBaseURL = h.Config.MediaBaseURL
	}
	var thumbByRel map[string]string
	if h.Media != nil && len(posts) > 0 {
		rels := make([]string, 0, len(posts))
		for _, p := range posts {
			if ref, ok := uploadRefFromURL(p.OGImageURL, mediaBaseURL, bp); ok {
				rels = append(rels, ref)
			}
		}
		if len(rels) > 0 {
			if resolved, err := h.Media.FindByRelPaths(rels, bp); err == nil && len(resolved) > 0 {
				thumbByRel = make(map[string]string, len(resolved))
				for ref, it := range resolved {
					if best := it.BestVariantURL(400); best != "" {
						thumbByRel[ref] = best
					}
				}
			}
		}
	}

	out := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		pubDate := p.PublishedAt
		if pubDate == "" {
			pubDate = p.CreatedAt
		}
		shortDate := pubDate
		if len(shortDate) >= 10 {
			shortDate = shortDate[:10]
		}
		thumb := p.OGImageURL
		if thumbByRel != nil {
			if ref, ok := uploadRefFromURL(thumb, mediaBaseURL, bp); ok {
				if best, found := thumbByRel[ref]; found {
					thumb = best
				}
			}
		}
		if thumb != "" && strings.HasPrefix(thumb, "/") && (bp == "" || !strings.HasPrefix(thumb, bp+"/")) {
			thumb = rc.URL(thumb)
		}
		out = append(out, map[string]any{
			"id":           p.ID,
			"title":        p.Title,
			"slug":         p.Slug,
			"post_type":    p.PostType,
			"excerpt":      p.Excerpt,
			"body_text":    content.PlainTextFromPost(p.Body, p.BodyMarkdown),
			"published_at": pubDate,
			"date":         shortDate,
			"author_name":  p.AuthorName,
			"thumbnail":    thumb,
			"url":          rc.PostURL(p),
		})
	}
	return out
}

func uploadRefFromURL(raw, mediaBaseURL, basePath string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(v, "//") {
		return "", false
	}
	if base := strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/"); base != "" && strings.HasPrefix(v, base+"/uploads/") {
		rel := strings.TrimPrefix(v, base+"/uploads/")
		if rel != "" && !strings.Contains(rel, "..") {
			return rel, true
		}
		return "", false
	}
	if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		if strings.Contains(v, "/uploads/") && !strings.Contains(v, "..") {
			return v, true
		}
		return "", false
	}
	bp := core.NormalizeBasePath(basePath)
	if bp != "" && strings.HasPrefix(v, bp+"/uploads/") {
		v = strings.TrimPrefix(v, bp)
	}
	if !strings.HasPrefix(v, "/uploads/") {
		return "", false
	}
	rel := strings.TrimPrefix(v, "/uploads/")
	if rel == "" || strings.Contains(rel, "..") {
		return "", false
	}
	return rel, true
}

func (h *Handler) serveThemeAsset(w http.ResponseWriter, r *http.Request) {
	// Expected path: /themes/{slug}/assets/{rest...}
	rel := strings.TrimPrefix(r.URL.Path, "/themes/")
	parts := strings.SplitN(rel, "/", 3)
	if len(parts) < 3 || parts[1] != "assets" {
		http.NotFound(w, r)
		return
	}
	slug, assetRel := parts[0], parts[2]
	if strings.Contains(slug, "..") || strings.Contains(assetRel, "..") {
		http.NotFound(w, r)
		return
	}
	if h.PkgStore != nil {
		if h.PkgStore.ServeActiveAsset(w, r, pkgstore.KindTheme, slug, assetRel) {
			return
		}
	}
	full := filepath.Join(h.Config.ThemesDir, slug, "assets", filepath.FromSlash(assetRel))
	serveSafeFile(w, r, filepath.Join(h.Config.ThemesDir, slug, "assets"), full)
}

func (h *Handler) servePackageAsset(w http.ResponseWriter, r *http.Request) {
	// Expected path: /assets/{themes|plugins|embeds}/{slug}/{hash}/{rest...}
	if h.PkgStore == nil {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/assets/")
	parts := strings.SplitN(rel, "/", 4)
	if len(parts) < 4 {
		http.NotFound(w, r)
		return
	}
	kindPlural, slug, contentHash, assetRel := parts[0], parts[1], parts[2], parts[3]
	if strings.Contains(slug, "..") || strings.Contains(contentHash, "..") || strings.Contains(assetRel, "..") {
		http.NotFound(w, r)
		return
	}
	h.PkgStore.ServePublicAsset(w, r, kindPlural, slug, contentHash, assetRel)
}

func (h *Handler) serveUpload(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/uploads/")
	if rel == "" || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	if h.Config != nil && h.Config.UsesObjectMedia() && h.Media != nil {
		h.Media.ServeUploadProxy(w, r, rel)
		return
	}
	base := h.Config.UploadsDir()
	full := filepath.Join(base, filepath.FromSlash(rel))
	serveSafeFile(w, r, base, full)
}

func (h *Handler) serveAdminStatic(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/")
	if strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	base := filepath.Join(h.Config.PublicDir, "admin")
	full := filepath.Join(h.Config.PublicDir, filepath.FromSlash(rel))
	if tryServeSafeFile(w, r, base, full, staticCacheControl(r)) {
		return
	}
	if r.URL.Path == core.DefaultFaviconPath {
		core.ServeDefaultFavicon(w, r)
		return
	}
	http.NotFound(w, r)
}

func serveSafeFile(w http.ResponseWriter, r *http.Request, allowedRoot, fullPath string) {
	absRoot, err1 := filepath.Abs(allowedRoot)
	absFull, err2 := filepath.Abs(fullPath)
	if err1 != nil || err2 != nil || !strings.HasPrefix(absFull, absRoot+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	fi, err := os.Stat(absFull)
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", staticCacheControl(r))
	http.ServeFile(w, r, absFull)
}

func staticCacheControl(r *http.Request) string {
	if r != nil && strings.TrimSpace(r.URL.Query().Get("v")) != "" {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=3600"
}

func parsePageQuery(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func buildPagination(current, perPage, total int, pagePrefix, firstURL string) map[string]any {
	totalPages := int(math.Ceil(float64(total) / float64(perPage)))
	if totalPages < 1 {
		totalPages = 1
	}
	pageURL := func(n int) string {
		if n <= 1 {
			return firstURL
		}
		return fmt.Sprintf("%s%d", pagePrefix, n)
	}
	var pages []map[string]any
	for i := 1; i <= totalPages; i++ {
		pages = append(pages, map[string]any{"num": i, "url": pageURL(i), "current": i == current})
	}
	prevURL, nextURL := "", ""
	if current > 1 {
		prevURL = pageURL(current - 1)
	}
	if current < totalPages {
		nextURL = pageURL(current + 1)
	}
	return map[string]any{
		"current":     current,
		"total_pages": totalPages,
		"total_items": total,
		"prev_url":    prevURL,
		"next_url":    nextURL,
		"pages":       pages,
	}
}

func buildPaginationQuery(current, perPage, total int, baseURL string) map[string]any {
	totalPages := int(math.Ceil(float64(total) / float64(perPage)))
	if totalPages < 1 {
		totalPages = 1
	}
	sep := "?"
	if strings.Contains(baseURL, "?") {
		sep = "&"
	}
	pageURL := func(n int) string {
		if n <= 1 {
			return baseURL
		}
		return fmt.Sprintf("%s%spage=%d", baseURL, sep, n)
	}
	var pages []map[string]any
	for i := 1; i <= totalPages; i++ {
		pages = append(pages, map[string]any{"num": i, "url": pageURL(i), "current": i == current})
	}
	prevURL, nextURL := "", ""
	if current > 1 {
		prevURL = pageURL(current - 1)
	}
	if current < totalPages {
		nextURL = pageURL(current + 1)
	}
	return map[string]any{
		"current":     current,
		"total_pages": totalPages,
		"total_items": total,
		"prev_url":    prevURL,
		"next_url":    nextURL,
		"pages":       pages,
	}
}

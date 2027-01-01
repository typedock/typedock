package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/embed"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/queue"
	"github.com/typedock/typedock/internal/reader"
	"github.com/typedock/typedock/internal/registry"
	"github.com/typedock/typedock/internal/theme"
)

// Handler serves all /admin/* web pages and /admin/api/* endpoints.
type Handler struct {
	Config                  *core.Config
	DB                      *db.DB
	Auth                    *auth.Service
	Site                    *content.SiteService
	Posts                   *content.PostService
	Categories              *content.CategoryService
	Tags                    *content.TagService
	Menus                   *content.MenuService
	Media                   *media.Service
	ThemeLoader             *theme.Loader
	ThemeSettings           *theme.SettingsService
	Components              *component.Registry
	Slots                   *component.SlotService
	Plugins                 *plugin.Manager
	Registry                *registry.Client
	Reader                  *reader.Service
	External                *external.Service
	Embeds                  *embed.Service
	EmbedLoader             *embed.Loader
	HTTPFetcher             *cache.HTTPFetcher
	Queue                   *queue.Queue
	Mail                    *mail.Service
	OnConfigReload          func() (*auth.Service, error)
	StorageHTTPClient       *http.Client // optional override for S3/R2 tests
	ImportHTTPClient        *http.Client // optional override for WXR media import tests
	tpl                     *templateEngine
	locales                 *adminCatalog
	authLimiter             *core.RateLimiter
	resetEmailLimiter       *core.RateLimiter
	fallbackUpdateFetcher   *cache.HTTPFetcher
	updateNowFunc           func() time.Time
	updateRecommendDelay    time.Duration
	updateAllowInsecureHTTP bool
	updateHTTPClient        *http.Client
}

var (
	authLimiterInitMu sync.Mutex
	registryInitMu    sync.Mutex
)

func (h *Handler) allowAuthRate(r *http.Request, bucket string) bool {
	authLimiterInitMu.Lock()
	limiter := h.authLimiter
	if limiter == nil {
		limiter = core.NewStrictRateLimiter(20, time.Minute, 10000)
		h.authLimiter = limiter
	}
	authLimiterInitMu.Unlock()
	return limiter.Allow(bucket + ":" + core.ClientIP(r))
}

func (h *Handler) allowedEmbedHosts() []string {
	if h.Site == nil {
		return nil
	}
	return content.ParseEmbedAllowedHosts(h.Site.Info().EmbedAllowedHosts)
}

func (h *Handler) componentRequiredCapability() func(string) string {
	if h.Components == nil {
		return nil
	}
	return h.Components.RequiredCapability
}

func safeScriptJSON(v any) string {
	b, _ := json.Marshal(v)
	s := string(b)
	s = strings.ReplaceAll(s, "</", `<\/`)
	s = strings.ReplaceAll(s, "\u2028", "\\u2028")
	s = strings.ReplaceAll(s, "\u2029", "\\u2029")
	return s
}

func NewHandler(h Handler) (*Handler, error) {
	tpl, err := newTemplateEngine()
	if err != nil {
		return nil, err
	}
	h.tpl = tpl
	h.locales = &adminCatalog{}
	if h.Config != nil && h.Config.DataDir != "" {
		h.locales.dir = filepath.Join(h.Config.DataDir, "locales", "core")
	}
	h.authLimiter = core.NewStrictRateLimiter(20, time.Minute, 10000)
	h.resetEmailLimiter = core.NewStrictRateLimiter(3, 10*time.Minute, 10000)
	return &h, nil
}

// Register mounts all admin routes wrapped with session + CSRF middleware.
func (h *Handler) Register(mux *http.ServeMux) {
	wrap := func(next http.Handler) http.Handler {
		return auth.SessionMiddleware(h.Auth)(auth.CSRFMiddleware(h.Config.SessionSecret)(next))
	}
	authed := func(fn http.HandlerFunc) http.Handler {
		return wrap(auth.RequireAuth(fn))
	}
	requirePerm := func(perm string, fn http.HandlerFunc) http.Handler {
		return wrap(auth.RequireAuth(auth.RequirePermission(perm)(fn)))
	}

	// Guest / Install / Auth
	mux.Handle("GET /admin/install", wrap(http.HandlerFunc(h.handleInstallGet)))
	mux.Handle("POST /admin/install", wrap(http.HandlerFunc(h.handleInstallPost)))
	mux.Handle("POST /admin/install/test-db", wrap(http.HandlerFunc(h.handleInstallTestDB)))
	mux.Handle("POST /admin/install/backup-upload", wrap(http.HandlerFunc(h.handleInstallBackupUpload)))
	mux.Handle("POST /admin/install/backup-inspect", wrap(http.HandlerFunc(h.handleInstallBackupInspect)))
	mux.Handle("GET /admin/login", wrap(http.HandlerFunc(h.handleLoginGet)))
	mux.Handle("POST /admin/login", wrap(http.HandlerFunc(h.handleLoginPost)))
	mux.Handle("POST /admin/logout", wrap(http.HandlerFunc(h.handleLogout)))
	h.registerRecoveryRoutes(mux, wrap)
	mux.Handle("GET /admin", authed(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
	}))

	// Dashboard & UI locale switcher
	mux.Handle("GET /admin/dashboard", authed(h.handleDashboard))
	mux.Handle("POST /admin/locale", authed(h.handleSetLocale))

	// Posts & Pages
	mux.Handle("GET /admin/posts", requirePerm("posts:read", h.handlePostsIndex))
	mux.Handle("GET /admin/posts/new", requirePerm("posts:create", h.handlePostNew))
	mux.Handle("POST /admin/posts", requirePerm("posts:create", h.handlePostCreate))
	mux.Handle("GET /admin/posts/{id}/edit", requirePerm("posts:read", h.handlePostEdit))
	mux.Handle("POST /admin/posts/{id}", requirePerm("posts:edit_own", h.handlePostUpdate))
	mux.Handle("POST /admin/posts/{id}/trash", requirePerm("posts:delete_own", h.handlePostTrash))
	mux.Handle("POST /admin/posts/{id}/restore", requirePerm("posts:edit_own", h.handlePostRestore))
	mux.Handle("POST /admin/posts/{id}/delete", requirePerm("posts:delete_own", h.handlePostDelete))
	mux.Handle("POST /admin/posts/{id}/revisions/{rev_id}/restore", requirePerm("posts:edit_own", h.handlePostRevisionRestore))

	mux.Handle("GET /admin/pages", requirePerm("pages:read", h.handlePagesIndex))
	mux.Handle("GET /admin/pages/new", requirePerm("pages:create", h.handlePageNew))

	// Media
	mux.Handle("GET /admin/media", requirePerm("media:read", h.handleMediaIndex))
	mux.Handle("POST /admin/media/upload", requirePerm("media:upload", h.handleMediaUploadForm))
	mux.Handle("POST /admin/media/{id}/delete", requirePerm("media:delete_own", h.handleMediaDelete))

	// Categories & Tags
	mux.Handle("GET /admin/categories", requirePerm("categories:manage", h.handleCategoriesIndex))
	mux.Handle("POST /admin/categories", requirePerm("categories:manage", h.handleCategoryCreate))
	mux.Handle("POST /admin/categories/{id}", requirePerm("categories:manage", h.handleCategoryUpdate))
	mux.Handle("POST /admin/categories/{id}/delete", requirePerm("categories:manage", h.handleCategoryDelete))

	mux.Handle("GET /admin/tags", requirePerm("tags:manage", h.handleTagsIndex))
	mux.Handle("POST /admin/tags", requirePerm("tags:manage", h.handleTagCreate))
	mux.Handle("POST /admin/tags/{id}/delete", requirePerm("tags:manage", h.handleTagDelete))

	// Menus
	mux.Handle("GET /admin/menus", requirePerm("menus:manage", h.handleMenusIndex))
	mux.Handle("POST /admin/menus", requirePerm("menus:manage", h.handleMenuCreate))
	mux.Handle("GET /admin/menus/{id}/edit", requirePerm("menus:manage", h.handleMenuEdit))
	mux.Handle("POST /admin/menus/{id}", requirePerm("menus:manage", h.handleMenuUpdate))
	mux.Handle("POST /admin/menus/{id}/delete", requirePerm("menus:manage", h.handleMenuDelete))

	// Users
	mux.Handle("GET /admin/users", requirePerm("users:manage", h.handleUsersIndex))
	mux.Handle("POST /admin/users", requirePerm("users:manage", h.handleUserCreate))
	mux.Handle("GET /admin/users/{id}/edit", requirePerm("users:manage", h.handleUserEdit))
	mux.Handle("POST /admin/users/{id}", requirePerm("users:manage", h.handleUserUpdate))
	mux.Handle("POST /admin/users/{id}/unlock", requirePerm("users:manage", h.handleUserUnlock))
	mux.Handle("POST /admin/users/{id}/delete", requirePerm("users:manage", h.handleUserDelete))

	// Themes, Theme Settings & Slots
	mux.Handle("GET /admin/themes", requirePerm("themes:manage", h.handleThemesIndex))
	mux.Handle("POST /admin/themes/upload", requirePerm("themes:manage", h.handleThemeUpload))
	mux.Handle("POST /admin/themes/{slug}/replace", requirePerm("themes:manage", h.handleThemeReplace))
	mux.Handle("POST /admin/themes/{slug}/rollback", requirePerm("themes:manage", h.handleThemeRollback))
	mux.Handle("POST /admin/themes/{slug}/restore-bundled", requirePerm("themes:manage", h.handleThemeRestoreBundled))
	mux.Handle("POST /admin/themes/{slug}/activate", requirePerm("themes:manage", h.handleThemeActivate))
	mux.Handle("GET /admin/theme-settings", requirePerm("themes:manage", h.handleThemeSettingsGet))
	mux.Handle("POST /admin/theme-settings", requirePerm("themes:manage", h.handleThemeSettingsPost))

	mux.Handle("GET /admin/slots", requirePerm("slots:manage", h.handleSlotsIndex))
	mux.Handle("POST /admin/slots", requirePerm("slots:manage", h.handleSlotAdd))
	mux.Handle("POST /admin/slots/{id}", requirePerm("slots:manage", h.handleSlotUpdate))
	mux.Handle("POST /admin/slots/{id}/delete", requirePerm("slots:manage", h.handleSlotDelete))

	// General Settings
	mux.Handle("GET /admin/settings", requirePerm("settings:manage", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
	}))
	mux.Handle("GET /admin/settings/general", requirePerm("settings:manage", h.handleSettingsGeneralGet))
	mux.Handle("POST /admin/settings/general", requirePerm("settings:manage", h.handleSettingsGeneralPost))
	mux.Handle("POST /admin/settings/languages", requirePerm("settings:manage", h.handlePublicLocalePost))
	mux.Handle("GET /admin/settings/translations", requirePerm("settings:manage", h.exportTranslations))
	requireTranslations := requirePerm("settings:manage", h.importTranslations)
	mux.Handle("POST /admin/settings/translations", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, i18n.MaxDictionaryBytes+8192)
		requireTranslations.ServeHTTP(w, r)
	}))

	// Editor & Media APIs
	mux.Handle("POST /admin/api/media/upload", requirePerm("media:upload", h.handleAPIMediaUpload))
	mux.Handle("GET /admin/api/media", requirePerm("media:read", h.handleAPIMediaList))
	mux.Handle("POST /admin/api/posts/{id}/autosave", requirePerm("posts:edit_own", h.handleAPIAutosave))
	mux.Handle("GET /admin/api/ogp", authed(h.handleAPIOGP))
	mux.Handle("GET /admin/api/link-card", authed(h.handleAPIOGP))
	mux.Handle("GET /admin/api/oembed", authed(h.handleAPIOEmbed))

	// Plugins
	h.registerPluginRoutes(mux, requirePerm)
	h.registerReaderScopeRoutes(mux, requirePerm)

	// 2FA Security, API Keys, SEO, Mail, Media & Data
	h.registerSecurityAndAPIRoutes(mux, wrap, authed, requirePerm)
	h.registerSEORoutes(mux, requirePerm)
	h.registerMailRoutes(mux, requirePerm)
	h.registerSettingsMediaRoutes(mux, requirePerm)
	h.registerSettingsDataRoutes(mux, requirePerm)
	h.registerExternalSourceRoutes(mux, requirePerm)
	h.registerEmbedRoutes(mux, requirePerm)
	h.registerQueueRoutes(mux, authed, requirePerm)
	h.registerUpdateRoutes(mux, requirePerm)
}

// --- Install & Auth ---

func (h *Handler) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	has, err := h.DB.HasUsers()
	if err != nil {
		http.Error(w, "Database temporarily unavailable. Please try again later.", http.StatusServiceUnavailable)
		return
	}
	if !has {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/install"), http.StatusFound)
		return
	}
	if auth.CurrentUser(r.Context()) != nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}
	h.render(w, r, "login.html", "", map[string]any{
		"email_reset_enabled": h.isEmailPasswordResetAvailable(),
	})
}

func (h *Handler) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	email := strings.TrimSpace(r.FormValue("email"))
	emailResetEnabled := h.isEmailPasswordResetAvailable()
	if !h.allowAuthRate(r, "login") {
		h.renderStatus(w, r, http.StatusTooManyRequests, "login.html", "", map[string]any{
			"error":               "Too many login attempts. Please wait a moment and try again.",
			"email":               email,
			"email_reset_enabled": emailResetEnabled,
		})
		return
	}
	pass := r.FormValue("password")
	user, err := h.Auth.Authenticate(email, pass)
	if err != nil {
		h.render(w, r, "login.html", "", map[string]any{
			"error":               err.Error(),
			"email":               email,
			"email_reset_enabled": emailResetEnabled,
		})
		return
	}
	if user.TwoFactorEnabled {
		if _, err := h.Auth.CreateSessionWith2FA(w, r, user.ID, false); err != nil {
			h.render(w, r, "login.html", "", map[string]any{"error": "Failed to create session", "email_reset_enabled": emailResetEnabled})
			return
		}
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login/2fa"), http.StatusFound)
		return
	}
	if _, err := h.Auth.CreateSession(w, r, user.ID); err != nil {
		h.render(w, r, "login.html", "", map[string]any{"error": "Failed to create session", "email_reset_enabled": emailResetEnabled})
		return
	}
	if auth.Can(user, "settings:manage") {
		setUpdateCheckPendingCookie(w, r)
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	h.Auth.DestroySession(w, r)
	http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
}

// --- Dashboard ---

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	recent, _, _ := h.Posts.List(content.PostFilter{PostType: "post", Limit: 8})
	u := auth.CurrentUser(r.Context())
	exposedSecrets := h.Config != nil && auth.Can(u, "settings:manage") && h.Config.HasExposedRootSecrets()
	h.render(w, r, "dashboard.html", "dashboard", map[string]any{
		"stats": map[string]any{
			"published_posts": h.Posts.CountByTypeStatus("post", "published"),
			"draft_posts":     h.Posts.CountByTypeStatus("post", "draft"),
			"pages":           h.Posts.CountByTypeStatus("page", ""),
			"media":           h.Media.Count(),
		},
		"recent_posts":           recent,
		"config_secrets_exposed": exposedSecrets,
	})
}

// --- Posts & Pages ---

func (h *Handler) handlePostsIndex(w http.ResponseWriter, r *http.Request) {
	h.renderPostList(w, r, "post")
}

func (h *Handler) handlePagesIndex(w http.ResponseWriter, r *http.Request) {
	h.renderPostList(w, r, "page")
}

func (h *Handler) renderPostList(w http.ResponseWriter, r *http.Request, postType string) {
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	isFiltered := statusFilter != "" || q != ""
	limit := 50
	if postType == "page" && !isFiltered {
		limit = 500
	}

	posts, _, _ := h.Posts.List(content.PostFilter{
		PostType: postType,
		Status:   statusFilter,
		Query:    q,
		Limit:    limit,
	})

	siteInfo := h.Site.Info()
	parentTitleByID := map[string]string{}
	entries := make([]pageTreeEntry, 0, len(posts))
	if postType == "page" {
		if !isFiltered {
			entries = sortPagesInTreeOrder(posts)
		} else {
			if allPages, _, err := h.Posts.List(content.PostFilter{PostType: "page", Limit: 500}); err == nil {
				for _, pg := range allPages {
					parentTitleByID[pg.ID] = pg.Title
				}
			}
			for _, p := range posts {
				entries = append(entries, pageTreeEntry{Post: p, Depth: 0})
			}
		}
	} else {
		for _, p := range posts {
			entries = append(entries, pageTreeEntry{Post: p, Depth: 0})
		}
	}

	rows := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		p := entry.Post
		publicPath := ""
		viewURL := ""
		isPreview := false
		if p.Slug != "" {
			publicPath = content.LocalizedPath(content.PostPublicPath(p, siteInfo), p.Locale, siteInfo.Language)
			if p.Status == "published" {
				viewURL = core.URL(r.Context(), publicPath)
			} else if p.Status != "trash" {
				viewURL = core.URL(r.Context(), publicPath) + "?preview=1"
				isPreview = true
			}
		}
		indentPx := entry.Depth * 22
		if indentPx > 88 {
			indentPx = 88
		}
		parentTitle := ""
		if postType == "page" && isFiltered && p.ParentID != "" {
			parentTitle = parentTitleByID[p.ParentID]
		}
		rows = append(rows, map[string]any{
			"ID":          p.ID,
			"Title":       p.Title,
			"Slug":        p.Slug,
			"Status":      p.Status,
			"AuthorName":  p.AuthorName,
			"UpdatedAt":   p.UpdatedAt,
			"PublicPath":  publicPath,
			"ViewURL":     viewURL,
			"IsPreview":   isPreview,
			"Depth":       entry.Depth,
			"IndentPx":    indentPx,
			"ParentTitle": parentTitle,
		})
	}

	nav, heading, singular, listPath, newPath := "posts", "Posts", "Post", "/admin/posts", "/admin/posts/new"
	if postType == "page" {
		nav, heading, singular, listPath, newPath = "pages", "Pages", "Page", "/admin/pages", "/admin/pages/new"
	}

	h.render(w, r, "posts_index.html", nav, map[string]any{
		"heading":           heading,
		"singular":          singular,
		"status_filter":     statusFilter,
		"query":             q,
		"base_list_url":     core.URL(r.Context(), listPath),
		"new_url":           core.URL(r.Context(), newPath),
		"posts":             rows,
		"content_languages": h.contentLocaleOptions(),
	})
}

func (h *Handler) handlePostNew(w http.ResponseWriter, r *http.Request) {
	h.handleNewPostInLocale(w, r, "post")
}

func (h *Handler) handlePageNew(w http.ResponseWriter, r *http.Request) {
	h.handleNewPostInLocale(w, r, "page")
}

func (h *Handler) handlePostEdit(w http.ResponseWriter, r *http.Request) {
	p, _ := h.loadPostFor(w, r, postActionEdit)
	if p == nil {
		return
	}
	h.renderPostEditor(w, r, p, p.PostType)
}

func (h *Handler) renderPostEditor(w http.ResponseWriter, r *http.Request, p *content.Post, postType string) {
	h.renderPostEditorWithOptions(w, r, p, postType, false, "", http.StatusOK, "")
}

func (h *Handler) renderPostEditorWithLocale(w http.ResponseWriter, r *http.Request, p *content.Post, postType string, missingParent bool, parentTranslationURL string) {
	h.renderPostEditorWithOptions(w, r, p, postType, missingParent, parentTranslationURL, http.StatusOK, "")
}

func (h *Handler) renderPostEditorWithOptions(w http.ResponseWriter, r *http.Request, p *content.Post, postType string, missingParent bool, parentTranslationURL string, status int, errMsg string) {
	siteInfo := h.Site.Info()
	if p != nil && strings.TrimSpace(p.Body) == "" && strings.TrimSpace(p.BodyMarkdown) != "" {
		cloned := *p
		cloned.Body = content.MarkdownToTiptapJSON(p.BodyMarkdown)
		p = &cloned
	}
	locale := p.Locale
	if locale == "" {
		locale = siteInfo.Language
	}
	links := h.editorLanguageLinks(r, p, locale, postType)
	nav, label := "posts", "Post"
	if postType == "page" {
		nav, label = "pages", "Page"
	}
	formAction := core.URL(r.Context(), "/admin/posts")
	if p.ID != "" {
		formAction = core.URL(r.Context(), "/admin/posts/"+p.ID)
	}

	selectedCats := map[string]bool{}
	for _, c := range p.Categories {
		selectedCats[c.ID] = true
	}
	allCats, err := h.Categories.ListInLocale(locale)
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Failed to load categories", err), http.StatusInternalServerError)
		return
	}
	catRows := make([]map[string]any, 0, len(allCats))
	for _, c := range allCats {
		catRows = append(catRows, map[string]any{"ID": c.ID, "Name": c.Name, "Selected": selectedCats[c.ID]})
	}

	selectedTags := map[string]bool{}
	for _, t := range p.Tags {
		selectedTags[t.ID] = true
	}
	allTags, err := h.Tags.ListInLocale(locale)
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Failed to load tags", err), http.StatusInternalServerError)
		return
	}
	tagRows := make([]map[string]any, 0, len(allTags))
	tagCatalog := make([]map[string]any, 0, len(allTags))
	for _, t := range allTags {
		sel := selectedTags[t.ID]
		tagRows = append(tagRows, map[string]any{"ID": t.ID, "Name": t.Name, "Slug": t.Slug, "PostCount": t.PostCount, "Selected": sel})
		tagCatalog = append(tagCatalog, map[string]any{"id": t.ID, "name": t.Name, "slug": t.Slug, "postCount": t.PostCount, "selected": sel})
	}
	tagsJSONBytes, _ := json.Marshal(tagCatalog)
	tagsJSONSafe := strings.ReplaceAll(string(tagsJSONBytes), "</", `<\/`)

	pubSource := p.PublishedAt
	if p.Status == "scheduled" && p.ScheduledAt != "" {
		pubSource = p.ScheduledAt
	}
	pubInput := core.UTCToLocalInput(pubSource, siteInfo.Timezone)

	var publicPath, publicURL, previewURL string
	if p.Slug != "" {
		publicPath = content.LocalizedPath(content.PostPublicPath(p, siteInfo), locale, siteInfo.Language)
		publicURL = core.URL(r.Context(), publicPath)
		previewURL = publicURL + "?preview=1"
	}

	var allPages []*content.Post
	if postType == "page" {
		allPages, _, err = h.Posts.List(content.PostFilter{PostType: "page", Locale: locale, Limit: 500})
		if err != nil {
			http.Error(w, core.PublicError(h.Config, "Failed to load parent pages", err), http.StatusInternalServerError)
			return
		}
	}
	customTemplates, inheritedTemplateLabel, effectiveTplLabels := h.buildTemplateSelectorData(p, postType, allPages)

	var parentPages []map[string]any
	slugInputValue := p.Slug
	parentPrefix := ""
	if postType == "page" {
		excluded := h.Posts.DescendantPageIDs(p.ID)
		if p.ID != "" {
			excluded[p.ID] = true
		}
		foundCurrentParent := p.ParentID == ""
		for _, pg := range allPages {
			if excluded[pg.ID] {
				continue
			}
			if pg.ID == p.ParentID {
				parentPrefix = pg.Slug + "/"
				foundCurrentParent = true
			}
			parentPages = append(parentPages, map[string]any{
				"ID":                     pg.ID,
				"Title":                  pg.Title,
				"Slug":                   pg.Slug,
				"EffectiveTemplateLabel": effectiveTplLabels[pg.ID],
				"Selected":               pg.ID == p.ParentID,
			})
		}
		if !foundCurrentParent && p.ParentID != "" {
			if curParent, perr := h.Posts.GetByID(p.ParentID); perr == nil && curParent != nil {
				parentPrefix = curParent.Slug + "/"
				title := curParent.Title
				if curParent.Status == "trash" {
					title += " (Trash)"
				} else if curParent.Status != "published" {
					title += " (" + curParent.Status + ")"
				}
				parentPages = append([]map[string]any{{
					"ID":                     curParent.ID,
					"Title":                  title,
					"Slug":                   curParent.Slug,
					"EffectiveTemplateLabel": effectiveTplLabels[curParent.ID],
					"Selected":               true,
				}}, parentPages...)
			} else {
				parentPages = append([]map[string]any{{
					"ID":       p.ParentID,
					"Title":    p.ParentID + " (Current)",
					"Slug":     "",
					"Selected": true,
				}}, parentPages...)
			}
		}
		if p.ParentID != "" && parentPrefix != "" && strings.HasPrefix(p.Slug, parentPrefix) {
			slugInputValue = strings.TrimPrefix(p.Slug, parentPrefix)
		}
	}

	routeWarnings := h.computeRouteWarnings(p, postType, siteInfo)

	var revisions []*content.PostRevision
	if p.ID != "" {
		revisions, _ = h.Posts.ListRevisions(p.ID, 15)
	}

	u := auth.CurrentUser(r.Context())
	var scopeOpts []component.ParamOption
	if h.Reader != nil && h.Reader.Scopes != nil {
		if scList, err := h.Reader.Scopes.List(); err == nil {
			for _, sc := range scList {
				scopeOpts = append(scopeOpts, component.ParamOption{
					Value: sc.Scope,
					Label: fmt.Sprintf("%s (%s)", sc.Name, sc.Scope),
				})
			}
		}
	}
	compCatalog := make(map[string]map[string]any)
	for _, d := range h.Components.List() {
		if d.RequiresCapability != "" && !auth.Can(u, d.RequiresCapability) {
			continue
		}
		schema := d.EditorSchema()
		if d.Type == content.ReaderGateComponentType && len(scopeOpts) > 0 {
			if origParams, ok := schema["params"].([]component.ParamSpec); ok {
				cloned := make([]component.ParamSpec, len(origParams))
				copy(cloned, origParams)
				for i := range cloned {
					if cloned[i].Name == "scopes" {
						cloned[i].Options = scopeOpts
					}
				}
				schema["params"] = cloned
			}
		}
		compCatalog[d.Type] = schema
	}
	compJSONSafe := safeScriptJSON(compCatalog)

	tplData := map[string]any{
		"post":                       p,
		"editor_locale":              locale,
		"editor_languages":           links,
		"missing_parent_translation": missingParent,
		"parent_translation_url":     parentTranslationURL,
		"post_type":                  postType,
		"post_type_label":            label,
		"form_action":                formAction,
		"published_at_input":         pubInput,
		"public_path":                publicPath,
		"public_url":                 publicURL,
		"preview_url":                previewURL,
		"parent_pages":               parentPages,
		"parent_prefix":              parentPrefix,
		"slug_input_value":           slugInputValue,
		"custom_templates":           customTemplates,
		"inherited_template_label":   inheritedTemplateLabel,
		"route_warnings":             routeWarnings,
		"permalink_mode":             siteInfo.PostPermalinkMode,
		"site_timezone":              siteInfo.Timezone,
		"seo_noindex":                strings.Contains(strings.ToLower(p.Robots), "noindex"),
		"categories":                 catRows,
		"tags":                       tagRows,
		"tags_json":                  tagsJSONSafe,
		"can_manage_categories":      auth.Can(u, "categories:manage"),
		"can_manage_tags":            auth.Can(u, "tags:manage"),
		"revisions":                  revisions,
		"component_defs_json":        compJSONSafe,
		"ai_writing_enabled":         h.Plugins != nil && h.Plugins.IsEnabled("simple-ai-writing"),
	}
	if errMsg != "" {
		tplData["flash_error"] = errMsg
	}
	h.renderStatus(w, r, status, "posts_edit.html", nav, tplData)
}

func postFromInput(base *content.Post, in content.PostInput) *content.Post {
	p := &content.Post{}
	if base != nil {
		*p = *base
	}
	p.Locale = in.Locale
	if p.Locale == "" && base != nil {
		p.Locale = base.Locale
	}
	p.TranslationGroupID = in.TranslationGroupID
	if p.TranslationGroupID == "" && base != nil {
		p.TranslationGroupID = base.TranslationGroupID
	}
	p.Title = in.Title
	p.Slug = in.Slug
	p.Body = in.Body
	p.Excerpt = in.Excerpt
	p.PostType = in.PostType
	p.ParentID = in.ParentID
	p.SortOrder = in.SortOrder
	p.Template = in.Template
	p.Layout = in.Layout
	p.Status = in.Status
	p.PublishedAt = in.PublishedAt
	p.ScheduledAt = in.ScheduledAt
	p.OGImageID = in.OGImageID
	p.SEOTitle = in.SEOTitle
	p.MetaDescription = in.MetaDescription
	p.CanonicalURL = in.CanonicalURL
	p.Robots = in.Robots
	p.Categories = make([]*content.Category, 0, len(in.CategoryIDs))
	for _, cid := range in.CategoryIDs {
		p.Categories = append(p.Categories, &content.Category{ID: cid})
	}
	p.Tags = make([]*content.Tag, 0, len(in.TagIDs))
	for _, tid := range in.TagIDs {
		p.Tags = append(p.Tags, &content.Tag{ID: tid})
	}
	return p
}

func (h *Handler) handlePostCreate(w http.ResponseWriter, r *http.Request) {
	u := auth.CurrentUser(r.Context())
	in, removed := h.parsePostForm(r, u, "", "")
	if in.Status == "trash" && !auth.CanDeleteContent(u, in.PostType, u.ID) {
		in.Status = "draft"
	}
	in.AuthorID = u.ID
	in.SaveRevision = true

	p, err := h.Posts.CreateContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), in)
	if err != nil {
		var partial *content.PartialPostSaveError
		if errors.As(err, &partial) {
			setFlash(w, r, "error", err.Error())
			http.Redirect(w, r, core.URL(r.Context(), "/admin/posts/"+partial.PostID+"/edit"), http.StatusFound)
			return
		}
		h.renderPostEditorWithOptions(w, r, postFromInput(nil, in), in.PostType, false, "", http.StatusUnprocessableEntity, err.Error())
		return
	}
	msg := "Saved successfully."
	if len(removed) > 0 {
		msg += " Removed restricted blocks: " + strings.Join(removed, ", ")
	}
	setFlash(w, r, "success", msg)
	http.Redirect(w, r, core.URL(r.Context(), "/admin/posts/"+p.ID+"/edit"), http.StatusFound)
}

func (h *Handler) handlePostUpdate(w http.ResponseWriter, r *http.Request) {
	existing, u := h.loadPostFor(w, r, postActionEdit)
	if existing == nil {
		return
	}
	id := existing.ID

	if !auth.CanModifyPublishedContent(u, nil, existing.PostType, existing.Status, existing.Status) {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}

	in, removed := h.parsePostForm(r, u, existing.PostType, existing.Locale)
	if in.Status == "trash" && existing.Status != "trash" && !auth.CanDeleteContent(u, existing.PostType, existing.AuthorID) {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}
	if existing.PostType == "page" {
		if _, hasSortOrder := r.PostForm["sort_order"]; !hasSortOrder {
			in.SortOrder = existing.SortOrder
		}
	}
	if _, hasLayout := r.PostForm["layout"]; !hasLayout {
		in.Layout = existing.Layout
	}
	// Preserve custom robots directives (e.g. "noindex, nofollow" or "noarchive")
	// when the noindex toggle state has not changed.
	wasNoindex := strings.Contains(strings.ToLower(existing.Robots), "noindex")
	wantNoindex := strings.Contains(strings.ToLower(in.Robots), "noindex")
	if wasNoindex == wantNoindex {
		in.Robots = existing.Robots
	}
	in.AuthorID = u.ID
	in.SaveRevision = true

	if _, err := h.Posts.UpdateContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), id, in); err != nil {
		h.renderPostEditorWithOptions(w, r, postFromInput(existing, in), existing.PostType, false, "", http.StatusUnprocessableEntity, err.Error())
		return
	}
	msg := "Updated successfully."
	if len(removed) > 0 {
		msg += " Removed restricted blocks: " + strings.Join(removed, ", ")
	}
	setFlash(w, r, "success", msg)
	http.Redirect(w, r, core.URL(r.Context(), "/admin/posts/"+id+"/edit"), http.StatusFound)
}

func (h *Handler) parsePostForm(r *http.Request, u *auth.User, forcedPostType, existingLocale string) (content.PostInput, []string) {
	_ = r.ParseForm()
	postType := forcedPostType
	if postType == "" {
		postType = r.FormValue("post_type")
	}
	if postType != "page" {
		postType = "post"
	}
	status := r.FormValue("status")
	if (status == "published" || status == "scheduled") && !auth.CanPublishContent(u, postType) {
		status = "draft"
	}

	siteInfo := h.Site.Info()
	pubAt := core.LocalInputToUTC(r.FormValue("published_at"), siteInfo.Timezone)

	rawBody := r.FormValue("body")
	filteredBody, removed := content.FilterUnsafeBlocksWithHosts(rawBody, h.componentRequiredCapability(), func(cap string) bool {
		return auth.Can(u, cap)
	}, h.allowedEmbedHosts())

	catIDs := r.Form["category_ids[]"]
	if catIDs == nil {
		catIDs = []string{}
	}
	tagIDs := r.Form["tag_ids[]"]
	if tagIDs == nil {
		tagIDs = []string{}
	}
	if postType == "post" && h.Tags != nil && auth.Can(u, "tags:manage") {
		seenTag := make(map[string]bool, len(tagIDs))
		for _, tid := range tagIDs {
			seenTag[tid] = true
		}
		newTags := r.Form["new_tags[]"]
		if len(newTags) > 50 {
			newTags = newTags[:50]
		}
		tagLocale := r.PostFormValue("locale")
		if tagLocale == "" {
			tagLocale = existingLocale
		}
		for _, rawName := range newTags {
			tag, err := h.Tags.FindOrCreateByNameInLocale(tagLocale, rawName)
			if err != nil || tag == nil {
				continue
			}
			if !seenTag[tag.ID] {
				tagIDs = append(tagIDs, tag.ID)
				seenTag[tag.ID] = true
			}
		}
	}

	schedAt := ""
	if status == "scheduled" && pubAt != "" {
		schedAt = pubAt
	}

	parentID := ""
	sortOrder := 0
	if postType == "page" {
		parentID = strings.TrimSpace(r.FormValue("parent_id"))
		if rawOrder := strings.TrimSpace(r.FormValue("sort_order")); rawOrder != "" {
			if n, err := strconv.Atoi(rawOrder); err == nil {
				sortOrder = n
			}
		}
	}
	return content.PostInput{
		Locale:             r.PostFormValue("locale"),
		TranslationGroupID: r.PostFormValue("translation_group_id"),
		Title:              strings.TrimSpace(r.FormValue("title")),
		Slug:               strings.TrimSpace(r.FormValue("slug")),
		Body:               filteredBody,
		Excerpt:            strings.TrimSpace(r.FormValue("excerpt")),
		PostType:           postType,
		ParentID:           parentID,
		SortOrder:          sortOrder,
		Template:           sanitizeTemplateInput(postType, r.FormValue("template")),
		Status:             status,
		PublishedAt:        pubAt,
		ScheduledAt:        schedAt,
		CategoryIDs:        catIDs,
		TagIDs:             tagIDs,
		OGImageID:          strings.TrimSpace(r.FormValue("og_image_id")),
		SEOTitle:           strings.TrimSpace(r.FormValue("seo_title")),
		MetaDescription:    strings.TrimSpace(r.FormValue("meta_description")),
		CanonicalURL:       core.SanitizeLinkURL(r.FormValue("canonical_url")),
		Robots:             robotsFromForm(r.FormValue("seo_noindex")),
	}, removed
}

func robotsFromForm(noindex string) string {
	if noindex == "1" || strings.EqualFold(noindex, "true") || strings.EqualFold(noindex, "on") {
		return "noindex, follow"
	}
	return ""
}

func (h *Handler) handlePostRevisionRestore(w http.ResponseWriter, r *http.Request) {
	revID := r.PathValue("rev_id")
	p, u := h.loadPostFor(w, r, postActionEdit)
	if p == nil {
		return
	}
	if !auth.CanModifyPublishedContent(u, nil, p.PostType, p.Status, p.Status) {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}
	id := p.ID
	var removed []string
	filterFn := func(rawBody string) string {
		filtered, rem := content.FilterUnsafeBlocksWithHosts(rawBody, h.componentRequiredCapability(), func(cap string) bool {
			return auth.Can(u, cap)
		}, h.allowedEmbedHosts())
		removed = rem
		return filtered
	}
	if _, err := h.Posts.RestoreRevisionExpectedVersionContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), id, revID, u.ID, p.Version, filterFn); err != nil {
		if errors.Is(err, content.ErrVersionConflict) {
			setFlash(w, r, "error", "This post was modified concurrently. Please reload and try again.")
		} else {
			setFlash(w, r, "error", err.Error())
		}
	} else {
		msg := "Revision restored (previous version saved to history)."
		if len(removed) > 0 {
			msg += " Removed restricted blocks: " + strings.Join(removed, ", ")
		}
		setFlash(w, r, "success", msg)
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/posts/"+id+"/edit"), http.StatusFound)
}

func (h *Handler) handlePostTrash(w http.ResponseWriter, r *http.Request) {
	p, _ := h.loadPostFor(w, r, postActionDelete)
	if p == nil {
		return
	}
	id := p.ID
	if err := h.Posts.TrashContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), id); err != nil {
		setFlash(w, r, "error", core.PublicError(h.Config, "Failed to move to trash", err))
	} else {
		setFlash(w, r, "success", "Moved to trash.")
	}
	http.Redirect(w, r, core.URL(r.Context(), listPathForType(p.PostType)), http.StatusFound)
}

func (h *Handler) handlePostRestore(w http.ResponseWriter, r *http.Request) {
	p, _ := h.loadPostFor(w, r, postActionEdit)
	if p == nil {
		return
	}
	id := p.ID
	if err := h.Posts.RestoreContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), id); err != nil {
		setFlash(w, r, "error", core.PublicError(h.Config, "Failed to restore content", err))
	} else {
		setFlash(w, r, "success", "Restored to draft.")
	}
	http.Redirect(w, r, core.URL(r.Context(), listPathForType(p.PostType)), http.StatusFound)
}

func (h *Handler) handlePostDelete(w http.ResponseWriter, r *http.Request) {
	p, _ := h.loadPostFor(w, r, postActionDelete)
	if p == nil {
		return
	}
	id := p.ID
	if err := h.Posts.DeleteContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), id); err != nil {
		message := "Failed to delete content"
		if errors.Is(err, content.ErrPostDeleteCleanup) {
			message = "Content deleted, but SEO cleanup failed"
		}
		setFlash(w, r, "error", core.PublicError(h.Config, message, err))
	} else {
		setFlash(w, r, "success", "Permanently deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), listPathForType(p.PostType)+"?status=trash"), http.StatusFound)
}

type postAction int

const (
	postActionEdit postAction = iota
	postActionDelete
)

// loadPostFor loads the post named by the {id} path value and checks that the current user may
// perform action on it (ownership included). On failure it writes 404 or 403 and returns nil.
// Route-level permissions only say "may edit some posts"; every handler that touches one post
// must go through this so the per-post check cannot be forgotten.
func (h *Handler) loadPostFor(w http.ResponseWriter, r *http.Request, action postAction) (*content.Post, *auth.User) {
	p, err := h.Posts.GetByID(r.PathValue("id"))
	if err != nil || p == nil {
		http.NotFound(w, r)
		return nil, nil
	}
	u := auth.CurrentUser(r.Context())
	allowed := false
	switch action {
	case postActionEdit:
		allowed = auth.CanEditContent(u, p.PostType, p.AuthorID)
	case postActionDelete:
		allowed = auth.CanDeleteContent(u, p.PostType, p.AuthorID)
	}
	if !allowed {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return nil, nil
	}
	return p, u
}

func listPathForType(postType string) string {
	if postType == "page" {
		return "/admin/pages"
	}
	return "/admin/posts"
}

// --- Media ---

func (h *Handler) handleMediaIndex(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	items, total, err := h.Media.List(q, "", 60, 0, core.BasePath(r.Context()))
	if err != nil {
		slog.Warn("admin: failed to list media", "err", err)
	}
	h.render(w, r, "media_index.html", "media", map[string]any{
		"items": items,
		"query": q,
		"total": total,
	})
}

func (h *Handler) handleMediaUploadForm(w http.ResponseWriter, r *http.Request) {
	maxBytes := int64(16 << 20)
	if h.Config != nil && h.Config.UploadMaxBytes > 0 {
		maxBytes = h.Config.UploadMaxBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			setFlash(w, r, "error", "Upload exceeds maximum allowed size.")
		} else {
			setFlash(w, r, "error", "Failed to read upload.")
		}
		http.Redirect(w, r, core.URL(r.Context(), "/admin/media"), http.StatusFound)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		setFlash(w, r, "error", "No file selected.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/media"), http.StatusFound)
		return
	}
	defer file.Close()
	u := auth.CurrentUser(r.Context())
	if _, err := h.Media.UploadContext(r.Context(), hdr.Filename, file, u.ID, core.BasePath(r.Context())); err != nil {
		msg := core.PublicError(h.Config, "Failed to upload file.", err)
		if media.IsClientUploadError(err) {
			msg = err.Error()
		}
		setFlash(w, r, "error", msg)
	} else {
		setFlash(w, r, "success", "File uploaded.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/media"), http.StatusFound)
}

func (h *Handler) handleMediaDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	item, err := h.Media.GetByID(id, "")
	if err != nil {
		setFlash(w, r, "error", "Failed to load media.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/media"), http.StatusFound)
		return
	}
	if item == nil {
		http.NotFound(w, r)
		return
	}
	u := auth.CurrentUser(r.Context())
	if !auth.Can(u, "media:manage_any") && (item.UploadedBy == "" || item.UploadedBy != u.ID) {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}
	if err := h.Media.Delete(id); err != nil {
		setFlash(w, r, "error", "Failed to delete media.")
	} else {
		setFlash(w, r, "success", "Media deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/media"), http.StatusFound)
}

// --- Categories & Tags ---

func (h *Handler) computeRouteWarnings(p *content.Post, postType string, info content.SiteInfo) []map[string]string {
	if p == nil || strings.TrimSpace(p.Slug) == "" {
		return nil
	}
	var out []map[string]string
	catMode := info.PostPermalinkMode == content.PermalinkModeCategory
	cleanSlug := strings.Trim(p.Slug, "/")
	parts := strings.Split(cleanSlug, "/")

	if postType == "page" {
		if parts[0] == info.PostsArchiveSlug || parts[0] == "posts" {
			out = append(out, map[string]string{
				"level": "warn",
				"text":  fmt.Sprintf("URL starts with posts archive prefix '/%s'. Posts routes take priority over pages under this prefix.", parts[0]),
			})
		}
		if len(parts) == 1 && h.Categories != nil {
			if cat, err := h.Categories.GetBySlug(parts[0]); err == nil && cat != nil {
				if catMode {
					out = append(out, map[string]string{
						"level": "info",
						"text":  fmt.Sprintf("Hub Page override: '/%s' matches category %q. Published static pages take priority over the automatic category archive.", parts[0], cat.Name),
					})
				} else {
					out = append(out, map[string]string{
						"level": "info",
						"text":  fmt.Sprintf("Matches category slug %q (currently served at /category/%s; if you switch to Category permalink mode, this page will override /%s).", cat.Name, cat.Slug, cat.Slug),
					})
				}
			}
		}
		if catMode && len(parts) == 2 && h.Categories != nil {
			if cat, err := h.Categories.GetBySlug(parts[0]); err == nil && cat != nil {
				if post, perr := h.Posts.GetBySlug(parts[1], "post", false); perr == nil && post != nil && post.Status != "trash" {
					out = append(out, map[string]string{
						"level": "warn",
						"text":  fmt.Sprintf("URL collision: '/%s' matches post %q. Static pages take priority and will shadow this post.", cleanSlug, post.Title),
					})
				}
			}
		}
	} else if catMode {
		if len(p.Categories) == 0 {
			out = append(out, map[string]string{
				"level": "info",
				"text":  fmt.Sprintf("No category selected: this post will be served at fallback URL '/%s/%s'.", info.PostsArchiveSlug, p.Slug),
			})
		} else {
			canonPath := strings.Trim(content.PostPublicPath(p, info), "/")
			if pg, err := h.Posts.GetBySlug(canonPath, "page", false); err == nil && pg != nil && pg.Status != "trash" {
				out = append(out, map[string]string{
					"level": "warn",
					"text":  fmt.Sprintf("URL collision: static page %q already uses '/%s' and takes priority over this post.", pg.Title, canonPath),
				})
			}
		}
	}
	return out
}

func (h *Handler) handleCategoriesIndex(w http.ResponseWriter, r *http.Request) {
	cats, _ := h.Categories.List()
	languages := h.contentLocaleOptions()
	siteInfo := h.Site.Info()
	pages, _, _ := h.Posts.List(content.PostFilter{PostType: "page", Limit: 500})
	pageBySlug := map[[2]string]*content.Post{}
	for _, pg := range pages {
		if pg.Status != "trash" {
			pageBySlug[[2]string{pg.Locale, pg.Slug}] = pg
		}
	}

	var editCat *content.Category
	if editID := strings.TrimSpace(r.URL.Query().Get("edit")); editID != "" {
		editCat, _ = h.Categories.GetByID(editID)
	}

	rows := make([]map[string]any, 0, len(cats))
	for _, c := range cats {
		pubPath := content.LocalizedPath(content.CategoryPublicPath(c.Slug, siteInfo), c.Locale, siteInfo.Language)
		row := map[string]any{
			"ID":          c.ID,
			"Locale":      c.Locale,
			"Name":        c.Name,
			"Slug":        c.Slug,
			"Description": c.Description,
			"PostCount":   c.PostCount,
			"PublicPath":  pubPath,
			"PublicURL":   core.URL(r.Context(), pubPath),
		}
		if pg, ok := pageBySlug[[2]string{c.Locale, c.Slug}]; ok {
			row["HubPageID"] = pg.ID
			row["HubPageTitle"] = pg.Title
			row["HubPageStatus"] = pg.Status
		}
		rows = append(rows, row)
	}

	h.render(w, r, "categories_index.html", "categories", map[string]any{
		"categories":        rows,
		"content_languages": languages,
		"edit_category":     editCat,
		"permalink_mode":    siteInfo.PostPermalinkMode,
	})
}

func (h *Handler) handleCategoryCreate(w http.ResponseWriter, r *http.Request) {
	if _, err := h.Categories.CreateInLocale(r.PostFormValue("locale"), r.FormValue("name"), r.FormValue("slug"), r.FormValue("description"), "", 0); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", "Category created.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/categories"), http.StatusFound)
}

func (h *Handler) handleCategoryUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	category, err := h.Categories.GetByID(id)
	if err != nil || category == nil {
		http.NotFound(w, r)
		return
	}
	if err := h.Categories.Update(id, r.FormValue("name"), r.FormValue("slug"), r.FormValue("description"), category.ParentID, category.SortOrder); err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/categories?edit="+id), http.StatusFound)
		return
	}
	if h.Embeds != nil {
		h.Embeds.ClearCache()
	}
	setFlash(w, r, "success", "Category updated.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/categories"), http.StatusFound)
}

func (h *Handler) handleCategoryDelete(w http.ResponseWriter, r *http.Request) {
	_ = h.Categories.Delete(r.PathValue("id"))
	if h.Embeds != nil {
		h.Embeds.ClearCache()
	}
	setFlash(w, r, "success", "Category deleted.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/categories"), http.StatusFound)
}

func (h *Handler) handleTagsIndex(w http.ResponseWriter, r *http.Request) {
	tags, _ := h.Tags.List()
	h.render(w, r, "tags_index.html", "tags", map[string]any{"tags": tags, "content_languages": h.contentLocaleOptions()})
}

func (h *Handler) handleTagCreate(w http.ResponseWriter, r *http.Request) {
	if _, err := h.Tags.CreateInLocale(r.PostFormValue("locale"), r.FormValue("name"), r.FormValue("slug")); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", "Tag created.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/tags"), http.StatusFound)
}

func (h *Handler) handleTagDelete(w http.ResponseWriter, r *http.Request) {
	_ = h.Tags.Delete(r.PathValue("id"))
	if h.Embeds != nil {
		h.Embeds.ClearCache()
	}
	setFlash(w, r, "success", "Tag deleted.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/tags"), http.StatusFound)
}

// --- Menus ---

func (h *Handler) handleMenusIndex(w http.ResponseWriter, r *http.Request) {
	menus, _ := h.Menus.List()
	m, _ := h.ThemeLoader.Active()
	themeLocations := buildThemeMenuLocations(m)
	menuRows := make([]map[string]any, 0, len(menus))
	for _, mn := range menus {
		flat, err := h.Menus.ListFlatItems(mn.ID)
		if err != nil {
			slog.Warn("admin: failed to list menu items", "menu_id", mn.ID, "err", err)
		}
		menuRows = append(menuRows, map[string]any{
			"ID":        mn.ID,
			"Locale":    mn.Locale,
			"Name":      mn.Name,
			"Location":  mn.Location,
			"ItemCount": len(flat),
		})
	}
	h.render(w, r, "menus_index.html", "menus", map[string]any{
		"menus":                menuRows,
		"content_languages":    h.contentLocaleOptions(),
		"theme_manifest":       m,
		"theme_menu_locations": themeLocations,
	})
}

func (h *Handler) handleMenuCreate(w http.ResponseWriter, r *http.Request) {
	loc := resolveSubmittedMenuLocation(
		r.FormValue("location"),
		r.FormValue("location_select"),
		r.FormValue("location_custom"),
	)
	m, err := h.Menus.CreateInLocale(r.PostFormValue("locale"), r.FormValue("name"), loc)
	if err != nil {
		msg := err.Error()
		if isUniqueConstraintError(err) {
			msg = h.locales.translator(h.adminLanguage(r)).Text("menus.location_in_use", nil)
		}
		setFlash(w, r, "error", msg)
		http.Redirect(w, r, core.URL(r.Context(), "/admin/menus"), http.StatusFound)
		return
	}
	setFlash(w, r, "success", "Menu created.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/menus/"+m.ID+"/edit"), http.StatusFound)
}

func (h *Handler) handleMenuEdit(w http.ResponseWriter, r *http.Request) {
	m, err := h.Menus.GetByID(r.PathValue("id"))
	if err != nil || m == nil {
		http.NotFound(w, r)
		return
	}
	activeTheme, err := h.ThemeLoader.Active()
	if err != nil {
		slog.Warn("admin: failed to load active theme for menu editor", "err", err)
	}
	themeLocations := buildThemeMenuLocations(activeTheme)
	locationInTheme := false
	for _, tl := range themeLocations {
		if tl["Key"] == m.Location {
			locationInTheme = true
			break
		}
	}

	rawPages, _, err := h.Posts.List(content.PostFilter{Locale: m.Locale, PostType: "page", Limit: 500})
	if err != nil {
		slog.Warn("admin: failed to list pages for menu editor", "err", err)
	}
	treePages := sortPagesInTreeOrder(rawPages)
	pageOpts := make([]map[string]any, 0, len(treePages))
	seenPages := make(map[string]bool, len(treePages))
	for _, entry := range treePages {
		if entry.Post.Status == "trash" {
			continue
		}
		prefix := ""
		if entry.Depth > 0 {
			prefix = strings.Repeat("— ", entry.Depth)
		}
		seenPages[entry.Post.ID] = true
		pageOpts = append(pageOpts, map[string]any{
			"id":    entry.Post.ID,
			"title": entry.Post.Title,
			"label": prefix + entry.Post.Title + " (/" + entry.Post.Slug + ")",
		})
	}

	rawPosts, _, err := h.Posts.List(content.PostFilter{Locale: m.Locale, PostType: "post", Limit: 200})
	if err != nil {
		slog.Warn("admin: failed to list posts for menu editor", "err", err)
	}
	postOpts := make([]map[string]any, 0, len(rawPosts))
	seenPosts := make(map[string]bool, len(rawPosts))
	for _, p := range rawPosts {
		if p.Status == "trash" {
			continue
		}
		seenPosts[p.ID] = true
		postOpts = append(postOpts, map[string]any{
			"id":    p.ID,
			"title": p.Title,
			"label": p.Title,
		})
	}

	rawCats, err := h.Categories.ListInLocale(m.Locale)
	if err != nil {
		slog.Warn("admin: failed to list categories for menu editor", "err", err)
	}
	catOpts := make([]map[string]any, 0, len(rawCats))
	seenCats := make(map[string]bool, len(rawCats))
	for _, c := range rawCats {
		seenCats[c.ID] = true
		catOpts = append(catOpts, map[string]any{
			"id":    c.ID,
			"title": c.Name,
			"label": c.Name + " (/" + c.Slug + ")",
		})
	}

	// Preserve any existing menu target outside the initial query limit (or trashed/deleted)
	// so opening and saving the editor never drops or corrupts existing entity links.
	appendMissingTarget := func(opts *[]map[string]any, seen map[string]bool, tID, fallback string, lookup func(string) (string, string, bool)) {
		if seen[tID] {
			return
		}
		seen[tID] = true
		if title, label, ok := lookup(tID); ok {
			*opts = append(*opts, map[string]any{"id": tID, "title": title, "label": label})
			return
		}
		fb := strings.TrimSpace(fallback)
		if fb == "" {
			fb = tID
		}
		*opts = append(*opts, map[string]any{"id": tID, "title": fb, "label": fb + " (" + tID + ")"})
	}
	for _, it := range m.Items {
		tID := strings.TrimSpace(it.TargetID)
		if tID == "" {
			continue
		}
		switch it.TargetType {
		case "page":
			appendMissingTarget(&pageOpts, seenPages, tID, it.Label, func(id string) (string, string, bool) {
				if p, perr := h.Posts.GetByID(id); perr == nil && p != nil {
					return p.Title, p.Title + " (/" + p.Slug + ")", true
				}
				return "", "", false
			})
		case "post":
			appendMissingTarget(&postOpts, seenPosts, tID, it.Label, func(id string) (string, string, bool) {
				if p, perr := h.Posts.GetByID(id); perr == nil && p != nil {
					return p.Title, p.Title, true
				}
				return "", "", false
			})
		case "category":
			appendMissingTarget(&catOpts, seenCats, tID, it.Label, func(id string) (string, string, bool) {
				if c, cerr := h.Categories.GetByID(id); cerr == nil && c != nil {
					return c.Name, c.Name + " (/" + c.Slug + ")", true
				}
				return "", "", false
			})
		}
	}

	targetsJSON := safeScriptJSON(map[string]any{
		"page":     pageOpts,
		"post":     postOpts,
		"category": catOpts,
	})
	editorItems := orderMenuItemsForEditor(m.Items)
	itemsJSON := safeScriptJSON(editorItems)

	h.render(w, r, "menus_edit.html", "menus", map[string]any{
		"menu":                 m,
		"theme_menu_locations": themeLocations,
		"location_in_theme":    locationInTheme,
		"menu_items_json":      itemsJSON,
		"menu_targets_json":    targetsJSON,
	})
}

func (h *Handler) handleMenuUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		setFlash(w, r, "error", "Failed to parse form: "+err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/menus/"+id+"/edit"), http.StatusFound)
		return
	}
	loc := resolveSubmittedMenuLocation(
		r.FormValue("location"),
		r.FormValue("location_select"),
		r.FormValue("location_custom"),
	)
	if err := h.Menus.Update(id, r.FormValue("name"), loc); err != nil {
		msg := err.Error()
		if isUniqueConstraintError(err) {
			msg = h.locales.translator(h.adminLanguage(r)).Text("menus.location_in_use", nil)
		}
		setFlash(w, r, "error", msg)
		http.Redirect(w, r, core.URL(r.Context(), "/admin/menus/"+id+"/edit"), http.StatusFound)
		return
	}
	existingMenu, menuErr := h.Menus.GetByID(id)
	if menuErr != nil {
		slog.Warn("admin: failed to load existing menu before update", "menu_id", id, "err", menuErr)
	}
	existingByID := map[string]*content.MenuItem{}
	if existingMenu != nil {
		for _, it := range existingMenu.Items {
			existingByID[it.ID] = it
		}
	}

	submittedIDs := r.Form["item_id[]"]
	labels := r.Form["item_label[]"]
	urls := r.Form["item_url[]"]
	targetTypes := r.Form["item_target_type[]"]
	targetIDs := r.Form["item_target_id[]"]
	depths := r.Form["item_depth[]"]

	var items []*content.MenuItem
	seenSubmittedID := map[string]bool{}
	itemRoot := make(map[string]string, len(labels))
	lastRootID := ""
	for i, lbl := range labels {
		lbl = strings.TrimSpace(lbl)
		if lbl == "" {
			continue
		}
		tType := "url"
		if i < len(targetTypes) {
			switch strings.TrimSpace(targetTypes[i]) {
			case "page", "post", "category", "url":
				tType = strings.TrimSpace(targetTypes[i])
			}
		}
		tID := ""
		if i < len(targetIDs) {
			tID = strings.TrimSpace(targetIDs[i])
		}
		u := ""
		if tType == "url" {
			u = "#"
			if i < len(urls) && strings.TrimSpace(urls[i]) != "" {
				if safe := core.SanitizeSafeURL(urls[i], true); safe != "" {
					u = safe
				}
			}
		} else if tID == "" {
			// Fallback to URL if target_id was left unselected
			tType = "url"
			u = "#"
		}
		depth := 0
		if i < len(depths) && strings.TrimSpace(depths[i]) == "1" {
			depth = 1
		}
		var prev *content.MenuItem
		itemID := ""
		if i < len(submittedIDs) {
			cand := strings.TrimSpace(submittedIDs[i])
			if cand != "" && !seenSubmittedID[cand] {
				if ex, ok := existingByID[cand]; ok {
					prev = ex
					itemID = ex.ID
				}
			}
		}
		if itemID == "" {
			itemID = core.NewID()
		}
		seenSubmittedID[itemID] = true

		parentID := ""
		if depth > 0 && lastRootID != "" {
			parentID = lastRootID
			// Preserve 3rd+ level nesting only when the existing parent remains
			// within the same top-level root subtree in this submission.
			if prev != nil && prev.ParentID != "" && prev.ParentID != lastRootID && seenSubmittedID[prev.ParentID] && itemRoot[prev.ParentID] == lastRootID {
				parentID = prev.ParentID
			}
			itemRoot[itemID] = lastRootID
		} else {
			lastRootID = itemID
			itemRoot[itemID] = itemID
		}
		mi := &content.MenuItem{
			ID:         itemID,
			ParentID:   parentID,
			Label:      lbl,
			URL:        u,
			TargetType: tType,
			TargetID:   tID,
		}
		if prev != nil {
			mi.CSSClass = prev.CSSClass
			mi.Icon = prev.Icon
		}
		items = append(items, mi)
	}
	if err := h.Menus.ReplaceItems(id, items); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "Menu saved.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/menus/"+id+"/edit"), http.StatusFound)
}

func (h *Handler) handleMenuDelete(w http.ResponseWriter, r *http.Request) {
	_ = h.Menus.Delete(r.PathValue("id"))
	setFlash(w, r, "success", "Menu deleted.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/menus"), http.StatusFound)
}

// --- Users ---

type adminUserRow struct {
	*auth.User
	IsLocked bool
}

func (h *Handler) handleUsersIndex(w http.ResponseWriter, r *http.Request) {
	users, _ := h.Auth.ListUsers()
	rows := make([]adminUserRow, 0, len(users))
	for _, u := range users {
		rows = append(rows, adminUserRow{
			User:     u,
			IsLocked: auth.IsUserLocked(u),
		})
	}
	data := map[string]any{"users": rows}
	if cur := auth.CurrentUser(r.Context()); cur != nil {
		for k, v := range h.buildTOTPViewData(cur) {
			data[k] = v
		}
	}
	h.render(w, r, "users_index.html", "users", data)
}

func (h *Handler) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	_, err := h.Auth.CreateUser(r.FormValue("email"), r.FormValue("name"), r.FormValue("password"), r.FormValue("role"), "")
	if err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "User created.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/users"), http.StatusFound)
}

func (h *Handler) handleUserEdit(w http.ResponseWriter, r *http.Request) {
	u, err := h.Auth.GetUserByID(r.PathValue("id"))
	if err != nil || u == nil {
		http.NotFound(w, r)
		return
	}
	h.render(w, r, "users_edit.html", "users", map[string]any{
		"user":        u,
		"user_locked": auth.IsUserLocked(u),
	})
}

func (h *Handler) handleUserUnlock(w http.ResponseWriter, r *http.Request) {
	tr := h.reqTranslator(r)
	id := r.PathValue("id")
	redirect := "/admin/users"
	if strings.TrimSpace(r.FormValue("redirect")) == "/admin/users/"+id+"/edit" {
		redirect = "/admin/users/" + id + "/edit"
	}
	u, err := h.Auth.GetUserByID(id)
	if err != nil || u == nil {
		setFlash(w, r, "error", tr.Text("users.not_found", nil))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/users"), http.StatusFound)
		return
	}
	if err := h.Auth.ClearLoginAttempts(u.ID); err != nil {
		slog.Error("admin unlock user failed", "target_user_id", u.ID, "err", err)
		setFlash(w, r, "error", tr.Text("users.unlock_failed", nil))
	} else {
		slog.Info("admin unlocked user account", "target_user_id", u.ID)
		setFlash(w, r, "success", tr.Text("users.unlocked_success", map[string]any{"email": u.Email}))
	}
	http.Redirect(w, r, core.URL(r.Context(), redirect), http.StatusFound)
}

func (h *Handler) handleUserUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := h.Auth.UpdateUser(
		id,
		r.FormValue("name"),
		r.FormValue("display_name"),
		r.FormValue("email"),
		r.FormValue("slug"),
		r.FormValue("role"),
		r.FormValue("bio"),
		r.FormValue("website_url"),
		r.FormValue("password"),
	)
	if err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "User updated.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/users/"+id+"/edit"), http.StatusFound)
}

func (h *Handler) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if cur := auth.CurrentUser(r.Context()); cur != nil && cur.ID == id {
		setFlash(w, r, "error", "Cannot delete your own account.")
	} else {
		_ = h.Auth.DeleteUser(id)
		setFlash(w, r, "success", "User deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/users"), http.StatusFound)
}

// --- Themes, Theme Settings & Slots ---

func (h *Handler) handleThemesIndex(w http.ResponseWriter, r *http.Request) {
	themes, _ := h.ThemeLoader.List()
	pkgManaged := h.usesPackageStore()
	canUpload := pkgManaged
	if !pkgManaged && h.Config != nil {
		canUpload = core.CheckDirWritable(h.Config.ThemesDir)
	}
	h.render(w, r, "themes_index.html", "themes", map[string]any{
		"themes":       themes,
		"active_theme": h.Site.Info().ActiveTheme,
		"stateless":    pkgManaged,
		"can_upload":   canUpload,
	})
}

func (h *Handler) handleThemeActivate(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if _, err := h.ThemeLoader.Activate(slug, false); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		if h.Site != nil && h.usesPackageStore() {
			h.Site.BumpSyncGen("packages")
		}
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", "Activated theme: "+slug)
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/themes"), http.StatusFound)
}

func (h *Handler) handleThemeSettingsGet(w http.ResponseWriter, r *http.Request) {
	m, err := h.ThemeLoader.Active()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	merged := h.ThemeSettings.All(m)

	groupKeys := make([]string, 0, len(m.Settings))
	for k := range m.Settings {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	var groups []map[string]any
	for _, gk := range groupKeys {
		g := m.Settings[gk]
		fieldKeys := make([]string, 0, len(g.Fields))
		for fk := range g.Fields {
			fieldKeys = append(fieldKeys, fk)
		}
		sort.Strings(fieldKeys)

		var fields []map[string]any
		for _, fk := range fieldKeys {
			f := g.Fields[fk]
			val := merged[gk][fk]
			strVal := ""
			boolVal := false
			if val != nil {
				if b, ok := val.(bool); ok {
					boolVal = b
					if b {
						strVal = "1"
					}
				} else {
					strVal = fmt.Sprint(val)
				}
			}
			var opts []map[string]any
			optKeys := make([]string, 0, len(f.Options))
			for ok := range f.Options {
				optKeys = append(optKeys, ok)
			}
			sort.Strings(optKeys)
			for _, ok := range optKeys {
				opts = append(opts, map[string]any{"Key": ok, "Label": f.Options[ok]})
			}
			fields = append(fields, map[string]any{
				"Key":       fk,
				"Type":      f.Type,
				"Label":     f.Label,
				"Hint":      f.Hint,
				"Value":     strVal,
				"BoolValue": boolVal,
				"Options":   opts,
			})
		}
		groups = append(groups, map[string]any{
			"Key":    gk,
			"Label":  g.Label,
			"Fields": fields,
		})
	}

	h.render(w, r, "theme_settings.html", "theme-settings", map[string]any{
		"theme_manifest": m,
		"groups":         groups,
	})
}

func (h *Handler) handleThemeSettingsPost(w http.ResponseWriter, r *http.Request) {
	m, err := h.ThemeLoader.Active()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = r.ParseForm()
	out := make(map[string]map[string]any)
	for gk, g := range m.Settings {
		gm := make(map[string]any)
		for fk, f := range g.Fields {
			formKey := fmt.Sprintf("settings[%s][%s]", gk, fk)
			if f.Type == "boolean" {
				gm[fk] = r.FormValue(formKey) == "1"
			} else {
				gm[fk] = r.FormValue(formKey)
			}
		}
		out[gk] = gm
	}
	if err := h.ThemeSettings.Save(m.Slug, out); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		if h.Embeds != nil {
			h.Embeds.ClearCache()
		}
		setFlash(w, r, "success", "Theme settings saved.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/theme-settings"), http.StatusFound)
}

func (h *Handler) handleSlotsIndex(w http.ResponseWriter, r *http.Request) {
	m, _ := h.ThemeLoader.Active()
	placements, _ := h.Slots.ListAll()
	curUser := auth.CurrentUser(r.Context())
	allComps := h.Components.List()
	comps := make([]*component.Definition, 0, len(allComps))

	var editPlacement *component.SlotPlacement
	if editID := strings.TrimSpace(r.URL.Query().Get("edit")); editID != "" {
		editPlacement, _ = h.Slots.GetByID(editID)
	}

	menus, err := h.Menus.List()
	if err != nil {
		slog.Warn("admin: failed to list menus for slots page", "err", err)
	}
	compLabelByType := map[string]string{}
	compMeta := map[string]map[string]any{}
	for _, c := range allComps {
		compLabelByType[c.Type] = c.Label
		if c.RequiresCapability != "" && !auth.Can(curUser, c.RequiresCapability) {
			continue
		}
		comps = append(comps, c)
		enrichedParams := enrichComponentParamsForSlots(c, menus)
		defaults := map[string]any{}
		var paramHints []string
		for _, ps := range enrichedParams {
			if ps.Default != nil {
				defaults[ps.Name] = ps.Default
			}
			hint := ps.Name + " (" + ps.Type + ")"
			if ps.Label != "" {
				hint = ps.Name + ": " + ps.Label
			}
			paramHints = append(paramHints, hint)
		}
		for k, v := range c.DefaultParams {
			defaults[k] = v
		}
		defJSON := "{}"
		if len(defaults) > 0 {
			if b, err := json.MarshalIndent(defaults, "", "  "); err == nil {
				defJSON = string(b)
			}
		}
		compMeta[c.Type] = map[string]any{
			"description": c.Description,
			"defaultJSON": defJSON,
			"defaults":    defaults,
			"params":      enrichedParams,
			"paramsHint":  strings.Join(paramHints, " / "),
		}
	}
	if editPlacement != nil && editPlacement.ComponentType != "" {
		foundComp := false
		for _, c := range comps {
			if c.Type == editPlacement.ComponentType {
				foundComp = true
				break
			}
		}
		if !foundComp {
			lbl := compLabelByType[editPlacement.ComponentType]
			if lbl == "" {
				lbl = editPlacement.ComponentType + " (Current)"
			}
			comps = append([]*component.Definition{{
				Type:  editPlacement.ComponentType,
				Label: lbl,
			}}, comps...)
		}
	}
	compMetaSafe := safeScriptJSON(compMeta)

	customCountBySlot := map[string]int{}
	for _, pl := range placements {
		customCountBySlot[pl.SlotName]++
	}

	slotLabelByKey := map[string]string{}
	var slotNames []map[string]any
	if m != nil {
		keys := make([]string, 0, len(m.Slots))
		for k := range m.Slots {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sd := m.Slots[k]
			lbl := sd.Label
			if lbl == "" {
				lbl = k
			}
			slotLabelByKey[k] = lbl
			var defParts []string
			for _, d := range sd.Defaults {
				name := d.Component
				if cl, ok := compLabelByType[d.Component]; ok && cl != "" {
					name = cl
				}
				defParts = append(defParts, name)
			}
			slotNames = append(slotNames, map[string]any{
				"Key":             k,
				"Label":           lbl,
				"ContextText":     strings.Join(sd.Context, ", "),
				"DefaultsSummary": strings.Join(defParts, ", "),
				"CustomCount":     customCountBySlot[k],
			})
		}
	}

	if editPlacement != nil && editPlacement.SlotName != "" {
		foundSlot := false
		for _, sn := range slotNames {
			if k, _ := sn["Key"].(string); k == editPlacement.SlotName {
				foundSlot = true
				break
			}
		}
		if !foundSlot {
			slotNames = append([]map[string]any{{
				"Key":             editPlacement.SlotName,
				"Label":           editPlacement.SlotName + " (Current)",
				"ContextText":     "",
				"DefaultsSummary": "",
				"CustomCount":     customCountBySlot[editPlacement.SlotName],
			}}, slotNames...)
		}
	}

	placementRows := make([]map[string]any, 0, len(placements))
	for _, pl := range placements {
		sLbl := slotLabelByKey[pl.SlotName]
		if sLbl == "" {
			sLbl = pl.SlotName
		}
		cLbl := compLabelByType[pl.ComponentType]
		if cLbl == "" {
			cLbl = pl.ComponentType
		}
		placementRows = append(placementRows, map[string]any{
			"ID":             pl.ID,
			"SlotName":       pl.SlotName,
			"SlotLabel":      sLbl,
			"ComponentType":  pl.ComponentType,
			"ComponentLabel": cLbl,
			"ParamsJSON":     pl.ParamsJSON,
			"SortOrder":      pl.SortOrder,
		})
	}

	h.render(w, r, "slots_index.html", "slots", map[string]any{
		"theme_manifest":       m,
		"slot_names":           slotNames,
		"components":           comps,
		"components_meta_json": compMetaSafe,
		"placements":           placementRows,
		"edit_placement":       editPlacement,
	})
}

func parseSlotParamsJSON(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}, nil
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return nil, fmt.Errorf("params must be valid JSON object: %w", err)
	}
	if params == nil {
		params = map[string]any{}
	}
	return params, nil
}

func (h *Handler) handleSlotAdd(w http.ResponseWriter, r *http.Request) {
	slotName := strings.TrimSpace(r.FormValue("slot_name"))
	compType := strings.TrimSpace(r.FormValue("component_type"))
	order, _ := strconv.Atoi(r.FormValue("sort_order"))

	if reqCap := h.Components.RequiredCapability(compType); reqCap != "" && !auth.Can(auth.CurrentUser(r.Context()), reqCap) {
		setFlash(w, r, "error", "You do not have permission to place this component.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/slots"), http.StatusFound)
		return
	}

	params, err := parseSlotParamsJSON(r.FormValue("params"))
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/slots"), http.StatusFound)
		return
	}
	if _, err := h.Slots.Add(slotName, compType, params, order, component.SlotConditions{}); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "Component added to slot.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/slots"), http.StatusFound)
}

func (h *Handler) handleSlotUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	slotName := strings.TrimSpace(r.FormValue("slot_name"))
	compType := strings.TrimSpace(r.FormValue("component_type"))
	order, _ := strconv.Atoi(r.FormValue("sort_order"))

	if reqCap := h.Components.RequiredCapability(compType); reqCap != "" && !auth.Can(auth.CurrentUser(r.Context()), reqCap) {
		setFlash(w, r, "error", "You do not have permission to place this component.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/slots?edit="+id), http.StatusFound)
		return
	}

	params, err := parseSlotParamsJSON(r.FormValue("params"))
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/slots?edit="+id), http.StatusFound)
		return
	}
	if err := h.Slots.Update(id, slotName, compType, params, order); err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/slots?edit="+id), http.StatusFound)
		return
	}
	setFlash(w, r, "success", "Slot placement updated.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/slots"), http.StatusFound)
}

func (h *Handler) handleSlotDelete(w http.ResponseWriter, r *http.Request) {
	_ = h.Slots.Delete(r.PathValue("id"))
	setFlash(w, r, "success", "Slot placement removed.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/slots"), http.StatusFound)
}

// --- General Settings ---

func (h *Handler) handleSettingsGeneralGet(w http.ResponseWriter, r *http.Request) {
	h.renderSettingsGeneral(w, r, http.StatusOK, "", nil)
}

func (h *Handler) renderSettingsGeneral(w http.ResponseWriter, r *http.Request, status int, errMsg string, siteOverride map[string]any) {
	siteInfo := h.Site.Info()
	pages, _, err := h.Posts.List(content.PostFilter{PostType: "page", Status: "published", Locale: siteInfo.Language, Limit: 100})
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Failed to load homepage choices", err), http.StatusInternalServerError)
		return
	}
	if siteInfo.HomePageID != "" && !slices.ContainsFunc(pages, func(p *content.Post) bool { return p.ID == siteInfo.HomePageID }) {
		page, err := h.Posts.GetByID(siteInfo.HomePageID)
		if err != nil {
			http.Error(w, core.PublicError(h.Config, "Failed to load the current homepage", err), http.StatusInternalServerError)
			return
		}
		if page != nil && page.PostType == "page" && page.Status == "published" && page.Locale == siteInfo.Language {
			pages = append(pages, page)
		}
	}
	favMediaID := strings.TrimSpace(siteInfo.FaviconMediaID)
	favPreviewURL := strings.TrimSpace(siteInfo.FaviconURL)
	if favPreviewURL == "" && favMediaID != "" && h.Media != nil {
		if item, err := h.Media.GetByID(favMediaID, ""); err == nil && item != nil {
			favPreviewURL = item.URL
		}
	}
	if favPreviewURL != "" {
		bp := core.BasePath(r.Context())
		if bp == "" || !strings.HasPrefix(favPreviewURL, bp+"/") {
			favPreviewURL = core.URL(r.Context(), favPreviewURL)
		}
	}
	publicDir := ""
	if h.Config != nil {
		publicDir = h.Config.PublicDir
	}
	defaultFaviconURL := core.AppendVersionQuery(
		core.URL(r.Context(), core.DefaultFaviconPath),
		core.SafeAssetVersion(publicDir, core.DefaultFaviconPath),
	)
	locales, err := h.Site.ConfiguredLocales()
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Failed to load public languages", err), http.StatusInternalServerError)
		return
	}
	canChangeDefaultLocale, err := h.Site.CanChangeDefaultPublicLocale()
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Failed to check public language state", err), http.StatusInternalServerError)
		return
	}
	defaultLocaleName := i18n.LocaleDisplayName(siteInfo.Language)
	hasDefaultLocale := false
	activeLocaleCount := 0
	for _, locale := range locales {
		if locale.Code == siteInfo.Language {
			hasDefaultLocale = true
			if locale.Name != "" {
				defaultLocaleName = locale.Name
			}
		}
		if locale.Active {
			activeLocaleCount++
		}
	}
	if !hasDefaultLocale && siteInfo.Language != "" {
		locales = append([]content.PublicLocale{{
			Code:   siteInfo.Language,
			Name:   defaultLocaleName,
			Active: true,
		}}, locales...)
		activeLocaleCount++
	}
	translate := h.locales.translator(h.adminLanguage(r))
	languagesModeBadge := translate.Text("settings.languages.mode_single", nil)
	if activeLocaleCount > 1 {
		languagesModeBadge = translate.Text("settings.languages.mode_multilingual", map[string]any{
			"count": activeLocaleCount,
		})
	}
	timezones := make([]TimezoneOption, 0, len(CommonTimezones)+1)
	tzFound := false
	for _, tz := range CommonTimezones {
		if tz.ID == siteInfo.Timezone {
			tzFound = true
		}
		timezones = append(timezones, tz)
	}
	if !tzFound && siteInfo.Timezone != "" {
		timezones = append([]TimezoneOption{{
			ID:    siteInfo.Timezone,
			Label: siteInfo.Timezone + " (Current)",
		}}, timezones...)
	}
	tplData := map[string]any{
		"multilingual":              activeLocaleCount > 1,
		"active_locale_count":       activeLocaleCount,
		"can_change_default_locale": canChangeDefaultLocale,
		"common_public_locales":     i18n.CommonPublicLocales,
		"default_locale_in_presets": i18n.IsCommonPublicLocale(siteInfo.Language),
		"default_locale_name":       defaultLocaleName,
		"languages_mode_badge":      languagesModeBadge,
		"public_locales":            locales,
		"missing_translation_mode":  h.Site.GetString(content.MissingTranslationModeOption, content.MissingTranslationNotFound),
		"pages":                     pages,
		"timezones":                 timezones,
		"favicon_media_id":          favMediaID,
		"favicon_preview_url":       favPreviewURL,
		"default_favicon_url":       defaultFaviconURL,
	}
	if errMsg != "" {
		tplData["flash_error"] = errMsg
	}
	if siteOverride != nil {
		tplData["site"] = siteOverride
	}
	h.renderStatus(w, r, status, "settings_general.html", "settings", tplData)
}

func generalSettingsOverride(siteInfo content.SiteInfo, r *http.Request, archiveSlug, permalinkMode string, ppp int) map[string]any {
	tz := strings.TrimSpace(r.FormValue("site_timezone"))
	if tz == "" {
		tz = siteInfo.Timezone
	}
	return map[string]any{
		"name":                strings.TrimSpace(r.FormValue("site_name")),
		"description":         strings.TrimSpace(r.FormValue("site_description")),
		"locale":              siteInfo.Language,
		"timezone":            tz,
		"home_mode":           strings.TrimSpace(r.FormValue("home_mode")),
		"home_page_id":        strings.TrimSpace(r.FormValue("home_page_id")),
		"posts_archive_slug":  archiveSlug,
		"posts_archive_label": strings.TrimSpace(r.FormValue("posts_archive_label")),
		"post_permalink_mode": permalinkMode,
		"posts_per_page":      ppp,
		"favicon_media_id":    strings.TrimSpace(r.FormValue("favicon_media_id")),
		"favicon_url":         siteInfo.FaviconURL,
		"embed_allowed_hosts": r.FormValue("embed_allowed_hosts"),
	}
}

func (h *Handler) handleSettingsGeneralPost(w http.ResponseWriter, r *http.Request) {
	ppp, _ := strconv.Atoi(r.FormValue("posts_per_page"))
	if ppp < 1 || ppp > 100 {
		ppp = 10
	}
	archiveSlug := content.Slugify(r.FormValue("posts_archive_slug"), "posts")
	opts := []content.Option{
		{Key: "site.name", Value: strings.TrimSpace(r.FormValue("site_name"))},
		{Key: "site.description", Value: strings.TrimSpace(r.FormValue("site_description"))},
	}
	if tz := strings.TrimSpace(r.FormValue("site_timezone")); tz != "" {
		if _, err := time.LoadLocation(tz); err == nil {
			opts = append(opts, content.Option{Key: "site.timezone", Value: tz})
		}
	}
	homeMode := strings.TrimSpace(r.FormValue("home_mode"))
	homePageID := strings.TrimSpace(r.FormValue("home_page_id"))
	permalinkMode := content.NormalizePermalinkMode(r.FormValue("post_permalink_mode"))
	if homeMode == "page" && homePageID == "" {
		h.renderSettingsGeneral(w, r, http.StatusUnprocessableEntity, "Select a published homepage in the default language.", generalSettingsOverride(h.Site.Info(), r, archiveSlug, permalinkMode, ppp))
		return
	}
	opts = append(opts,
		content.Option{Key: "site.home_mode", Value: homeMode},
		content.Option{Key: "site.home_page_id", Value: homePageID},
		content.Option{Key: "site.posts_archive_slug", Value: archiveSlug},
		content.Option{Key: "site.posts_archive_label", Value: strings.TrimSpace(r.FormValue("posts_archive_label"))},
		content.Option{Key: "site.post_permalink_mode", Value: permalinkMode},
		content.Option{Key: "site.posts_per_page", Value: ppp},
	)

	if mode := r.PostFormValue("missing_translation_mode"); mode != "" {
		switch mode {
		case content.MissingTranslationNotFound, content.MissingTranslationFallback:
			opts = append(opts, content.Option{Key: content.MissingTranslationModeOption, Value: mode})
		default:
			translate := h.locales.translator(h.adminLanguage(r))
			setFlash(w, r, "error", translate.Text("settings.languages.invalid_missing_translation", nil))
			http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
			return
		}
	}

	if _, hasEmbedHosts := r.PostForm["embed_allowed_hosts"]; hasEmbedHosts {
		normalized := strings.Join(content.ParseEmbedAllowedHosts(r.FormValue("embed_allowed_hosts")), "\n")
		opts = append(opts, content.Option{Key: "content.embed_allowed_hosts", Value: normalized})
	}

	if _, hasFavField := r.PostForm["favicon_media_id"]; hasFavField {
		favMediaID := strings.TrimSpace(r.FormValue("favicon_media_id"))
		if favMediaID == "" {
			opts = append(opts,
				content.Option{Key: "site.favicon_media_id", Value: ""},
				content.Option{Key: "site.favicon_url", Value: ""},
			)
		} else if h.Media != nil {
			if item, err := h.Media.GetByID(favMediaID, ""); err == nil && item != nil && strings.HasPrefix(item.MimeType, "image/") {
				opts = append(opts,
					content.Option{Key: "site.favicon_media_id", Value: item.ID},
					content.Option{Key: "site.favicon_url", Value: item.URL},
				)
			}
		}
	}

	if err := h.Site.ValidateOptions(opts); err != nil {
		h.renderSettingsGeneral(w, r, http.StatusUnprocessableEntity, "Failed to save general settings: "+err.Error(), generalSettingsOverride(h.Site.Info(), r, archiveSlug, permalinkMode, ppp))
		return
	}

	localeChanged := false
	changedLocale := ""
	if rawSiteLang := strings.TrimSpace(r.PostFormValue("site_language")); rawSiteLang != "" {
		requestedLang := rawSiteLang
		requestedName := ""
		if rawSiteLang == "__custom__" {
			requestedLang = strings.TrimSpace(r.PostFormValue("site_language_custom"))
			requestedName = strings.TrimSpace(r.PostFormValue("site_language_custom_name"))
		}
		currentLang := h.Site.Info().Language
		if rawSiteLang == "__custom__" || i18n.Normalize(requestedLang) != currentLang {
			if err := h.Site.ChangeDefaultPublicLocale(requestedLang, requestedName); err != nil {
				translate := h.locales.translator(h.adminLanguage(r))
				setFlash(w, r, "error", translate.Text("settings.general.site_lang_error", map[string]any{"reason": err.Error()}))
				http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
				return
			}
			localeChanged = true
			changedLocale = h.Site.Info().Language
		}
	}

	if err := h.Site.SetMany("general", opts); err != nil {
		if localeChanged {
			setFlash(w, r, "error", fmt.Sprintf("Default public language was updated to %s, but saving the remaining general settings failed: %s", changedLocale, err.Error()))
		} else {
			setFlash(w, r, "error", "Failed to save general settings: "+err.Error())
		}
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
		return
	}
	setFlash(w, r, "success", "General settings saved.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
}

func (h *Handler) handlePublicLocalePost(w http.ResponseWriter, r *http.Request) {
	active := r.PostFormValue("action") != "disable"
	translate := h.locales.translator(h.adminLanguage(r))
	if err := h.Site.SetPublicLocale(r.PostFormValue("locale"), r.PostFormValue("name"), active); err != nil {
		setFlash(w, r, "error", translate.Text("settings.languages.error", map[string]any{"reason": err.Error()}))
	} else {
		setFlash(w, r, "success", translate.Text("settings.languages.saved", nil))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/general"), http.StatusFound)
}

// --- Flash Cookies ---

func setFlash(w http.ResponseWriter, r *http.Request, kind, msg string) {
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "td_flash_" + kind,
		Value:    url.QueryEscape(msg),
		Path:     cookiePath,
		MaxAge:   60,
		HttpOnly: true,
		Secure:   core.IsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func popFlash(w http.ResponseWriter, r *http.Request) (success, errMsg string) {
	cookiePath := core.BasePath(r.Context())
	if cookiePath == "" {
		cookiePath = "/"
	}
	for _, kind := range []string{"success", "error"} {
		if c, err := r.Cookie("td_flash_" + kind); err == nil && c.Value != "" {
			decoded, _ := url.QueryUnescape(c.Value)
			if kind == "success" {
				success = decoded
			} else {
				errMsg = decoded
			}
			http.SetCookie(w, &http.Cookie{
				Name:     "td_flash_" + kind,
				Value:    "",
				Path:     cookiePath,
				MaxAge:   -1,
				HttpOnly: true,
			})
		}
	}
	return
}

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/audit"
	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/theme"
)

// Handler serves the TypeDock-compatible REST API v1 (/api/v1/*).
type Handler struct {
	Config      *core.Config
	Logger      *slog.Logger
	Auth        *auth.Service
	Site        *content.SiteService
	Posts       *content.PostService
	Categories  *content.CategoryService
	Tags        *content.TagService
	Media       *media.Service
	ThemeLoader *theme.Loader
	Components  *component.Registry
	External    *external.Service
	Audit       *audit.Service
	// MediaImportHTTPClient optionally overrides the HTTP client for POST /api/v1/media/import (tests only).
	// When nil (default), SSRF protection and core.NewSafeHTTPClient are always enforced.
	MediaImportHTTPClient *http.Client

	limiterOnce       sync.Once
	revalidateLimiter *core.RateLimiter
}

func (h *Handler) getRevalidateLimiter() *core.RateLimiter {
	h.limiterOnce.Do(func() {
		h.revalidateLimiter = core.NewRateLimiter(30, time.Minute)
	})
	return h.revalidateLimiter
}

func (h *Handler) writeInternalError(w http.ResponseWriter, status int, fallback string, err error) {
	if err != nil {
		if h.Logger != nil {
			h.Logger.Error(fallback, "err", err)
		} else {
			slog.Error(fallback, "err", err)
		}
	}
	writeJSONError(w, status, core.PublicError(h.Config, fallback, err))
}

// Register mounts all /api/v1/* endpoints onto mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1", h.handleRoot)
	// /api/v1/manifest exposes CMS version, theme, templates, components, and embed hosts;
	// require a valid Bearer API key (or authenticated admin session) so automated scanners cannot fingerprint it.
	mux.HandleFunc("GET /api/v1/manifest", h.withAPIKeyOrSession(h.handleManifest))
	mux.HandleFunc("GET /api/v1/openapi.json", h.withAPIKeyOrSession(func(w http.ResponseWriter, r *http.Request, _ *auth.User, _ *auth.APIKey) {
		h.handleOpenAPI(w, r)
	}))

	// Posts
	mux.HandleFunc("GET /api/v1/posts", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentList(w, r, u, k, "post")
	}))
	mux.HandleFunc("POST /api/v1/posts", h.withAPIKey("posts:create", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentCreate(w, r, u, k, "post")
	}))
	mux.HandleFunc("GET /api/v1/posts/{id}", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentGet(w, r, u, k, "post")
	}))
	mux.HandleFunc("PUT /api/v1/posts/{id}", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "post")
	}))
	mux.HandleFunc("PATCH /api/v1/posts/{id}", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "post")
	}))
	mux.HandleFunc("DELETE /api/v1/posts/{id}", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentDelete(w, r, u, k, "post")
	}))

	// Pages
	mux.HandleFunc("GET /api/v1/pages", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentList(w, r, u, k, "page")
	}))
	mux.HandleFunc("POST /api/v1/pages", h.withAPIKey("pages:create", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentCreate(w, r, u, k, "page")
	}))
	mux.HandleFunc("GET /api/v1/pages/{id}", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentGet(w, r, u, k, "page")
	}))
	mux.HandleFunc("PUT /api/v1/pages/{id}", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "page")
	}))
	mux.HandleFunc("PATCH /api/v1/pages/{id}", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "page")
	}))
	mux.HandleFunc("DELETE /api/v1/pages/{id}", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentDelete(w, r, u, k, "page")
	}))

	// Categories & Tags
	mux.HandleFunc("GET /api/v1/categories", h.withAPIKey("posts:read", h.handleCategoryList))
	mux.HandleFunc("POST /api/v1/categories", h.withAPIKey("categories:manage", h.handleCategoryCreate))
	mux.HandleFunc("DELETE /api/v1/categories/{id}", h.withAPIKey("categories:manage", h.handleCategoryDelete))

	mux.HandleFunc("GET /api/v1/tags", h.withAPIKey("posts:read", h.handleTagList))
	mux.HandleFunc("POST /api/v1/tags", h.withAPIKey("tags:manage", h.handleTagCreate))
	mux.HandleFunc("DELETE /api/v1/tags/{id}", h.withAPIKey("tags:manage", h.handleTagDelete))

	// Media
	mux.HandleFunc("GET /api/v1/media", h.withAPIKey("media:read", h.handleMediaList))
	mux.HandleFunc("POST /api/v1/media", h.withAPIKey("media:upload", h.handleMediaUpload))
	mux.HandleFunc("POST /api/v1/media/import", h.withAPIKey("media:upload", h.handleMediaImport))
	mux.HandleFunc("GET /api/v1/media/{id}", h.withAPIKey("media:read", h.handleMediaGet))
	mux.HandleFunc("DELETE /api/v1/media/{id}", h.withAPIKey("", h.handleMediaDelete))

	// External Sources on-demand webhook revalidate (authenticated via per-source revalidate_secret)
	h.registerRevisionAndTermPatchRoutes(mux)
	h.registerAuditRoutes(mux)

	mux.HandleFunc("POST /api/v1/sources/{slug}/revalidate", h.handleSourceRevalidate)
}

type authedHandler func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey)

func (h *Handler) withAPIKey(perm string, fn authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, key, err := h.Auth.AuthenticateBearerRequest(r)
		if err != nil || u == nil || key == nil {
			writeJSONError(w, http.StatusUnauthorized, "Valid Bearer API key is required")
			return
		}
		if perm != "" && (!auth.Can(u, perm) || !key.Allows(perm)) {
			writeForbiddenScope(w, "Insufficient permissions for "+perm, perm)
			return
		}
		fn(w, r, u, key)
	}
}

func (h *Handler) withAPIKeyOrSession(fn authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.Auth != nil {
			if u, key, err := h.Auth.AuthenticateBearerRequest(r); err == nil && u != nil && key != nil {
				fn(w, r, u, key)
				return
			}
			if u, _, verified, err := h.Auth.AuthenticateRequestFull(r); err == nil && u != nil && (!u.TwoFactorEnabled || verified) {
				fn(w, r, u, nil)
				return
			}
		}
		writeJSONError(w, http.StatusUnauthorized, "Authentication required")
	}
}

func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":    "TypeDock REST API",
		"version": "v1",
		"endpoints": map[string]string{
			"manifest":     core.URL(r.Context(), "/api/v1/manifest"),
			"openapi":      core.URL(r.Context(), "/api/v1/openapi.json"),
			"posts":        core.URL(r.Context(), "/api/v1/posts"),
			"pages":        core.URL(r.Context(), "/api/v1/pages"),
			"categories":   core.URL(r.Context(), "/api/v1/categories"),
			"tags":         core.URL(r.Context(), "/api/v1/tags"),
			"media":        core.URL(r.Context(), "/api/v1/media"),
			"media_import": core.URL(r.Context(), "/api/v1/media/import"),
		},
	})
}

func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	info := h.Site.Info()
	locales, err := h.Site.PublicLocales()
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to list site languages", err)
		return
	}
	activeTheme := ""
	pageTemplates := []map[string]string{}
	postTemplates := []map[string]string{}
	if h.ThemeLoader != nil {
		if m, err := h.ThemeLoader.Active(); err == nil && m != nil {
			activeTheme = m.Slug
		}
		for _, opt := range h.ThemeLoader.ListCustomTemplates("page") {
			pageTemplates = append(pageTemplates, map[string]string{
				"name":  opt.Name,
				"label": opt.Label,
				"file":  opt.File,
			})
		}
		for _, opt := range h.ThemeLoader.ListCustomTemplates("post") {
			postTemplates = append(postTemplates, map[string]string{
				"name":  opt.Name,
				"label": opt.Label,
				"file":  opt.File,
			})
		}
	}
	var compTypes []string
	compSchemas := map[string]any{}
	if h.Components != nil {
		for _, c := range h.Components.List() {
			compTypes = append(compTypes, c.Type)
			schema := c.EditorSchema()
			if c.RequiresCapability != "" {
				schema["requires_capability"] = c.RequiresCapability
			}
			compSchemas[c.Type] = schema
		}
	}
	embedHosts := content.ParseEmbedAllowedHosts(info.EmbedAllowedHosts)
	if embedHosts == nil {
		embedHosts = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"cms":                 "TypeDock",
			"version":             core.Version,
			"api_version":         "v1",
			"site_name":           info.Name,
			"site_description":    info.Description,
			"language":            info.Language,
			"default_locale":      info.Language,
			"locales":             locales,
			"posts_archive_slug":  info.PostsArchiveSlug,
			"active_theme":        activeTheme,
			"components":          compTypes,
			"component_schemas":   compSchemas,
			"page_templates":      pageTemplates,
			"post_templates":      postTemplates,
			"embed_allowed_hosts": embedHosts,
			"available_scopes":    auth.ValidScopes(),
			"effective_scopes":    auth.EffectiveScopes(u, k),
			"endpoints": map[string]string{
				"openapi":      core.URL(r.Context(), "/api/v1/openapi.json"),
				"posts":        core.URL(r.Context(), "/api/v1/posts"),
				"pages":        core.URL(r.Context(), "/api/v1/pages"),
				"categories":   core.URL(r.Context(), "/api/v1/categories"),
				"tags":         core.URL(r.Context(), "/api/v1/tags"),
				"media":        core.URL(r.Context(), "/api/v1/media"),
				"media_import": core.URL(r.Context(), "/api/v1/media/import"),
			},
		},
	})
}

type contentPayload struct {
	Locale             *string  `json:"locale"`
	TranslationGroupID *string  `json:"translation_group_id"`
	Title              *string  `json:"title"`
	Slug               *string  `json:"slug"`
	Body               *string  `json:"body"`
	BodyHTML           *string  `json:"body_html"`
	BodyMarkdown       *string  `json:"body_markdown"`
	Excerpt            *string  `json:"excerpt"`
	ParentID           *string  `json:"parent_id"`
	ParentSlug         *string  `json:"parent_slug"`
	SortOrder          *int     `json:"sort_order"`
	Template           *string  `json:"template"`
	Layout             *string  `json:"layout"`
	Status             *string  `json:"status"`
	PublishedAt        *string  `json:"published_at"`
	ScheduledAt        *string  `json:"scheduled_at"`
	CategoryIDs        []string `json:"category_ids"`
	TagIDs             []string `json:"tag_ids"`
	OGImageID          *string  `json:"og_image_id"`
	SEOTitle           *string  `json:"seo_title"`
	MetaDescription    *string  `json:"meta_description"`
	CanonicalURL       *string  `json:"canonical_url"`
	Robots             *string  `json:"robots"`
	ExternalSource     *string  `json:"external_source"`
	ExternalID         *string  `json:"external_id"`
	ExternalURL        *string  `json:"external_url"`
}

// canEditWithKey enforces both user RBAC and API key scope granularity so service
// accounts (and least-privilege keys belonging to admins) cannot bypass scope boundaries.
func canEditWithKey(u *auth.User, k *auth.APIKey, postType, authorID string) bool {
	if u == nil || !auth.CanEditContent(u, postType, authorID) {
		return false
	}
	if k == nil {
		return true
	}
	if k.Allows(postType + "s:edit_any") {
		return true
	}
	return authorID != "" && authorID == u.ID && k.Allows(postType+"s:edit_own")
}

func canReadPost(u *auth.User, k *auth.APIKey, postType string, p *content.Post) bool {
	if p == nil {
		return false
	}
	if p.Status == "published" && !p.HasReaderGate {
		return true
	}
	if u != nil && p.AuthorID != "" && p.AuthorID == u.ID {
		return true
	}
	return canEditWithKey(u, k, postType, p.AuthorID)
}

func (h *Handler) handleContentList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	q := r.URL.Query()
	locale := ""
	if value := strings.TrimSpace(q.Get("locale")); value != "" {
		var ok bool
		locale, ok = h.resolveContentLocale(w, value)
		if !ok {
			return
		}
	}
	groupID := strings.TrimSpace(q.Get("translation_group_id"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}

	// Exact lookup by (external_source, external_id)
	extSrc := strings.TrimSpace(q.Get("external_source"))
	extID := strings.TrimSpace(q.Get("external_id"))
	if extSrc != "" && extID != "" {
		p, err := h.Posts.GetByExternalID(extSrc, extID)
		if err != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to load content", err)
			return
		}
		items := []*content.Post{}
		if p != nil && p.PostType == postType && (locale == "" || p.Locale == locale) &&
			(groupID == "" || p.TranslationGroupID == groupID) && canReadPost(u, k, postType, p) {
			items = append(items, p)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": toPostDTOs(items),
			"meta": map[string]any{"total": len(items), "page": 1, "limit": limit},
		})
		return
	}

	// Exact lookup by slug
	if slug := strings.Trim(strings.TrimSpace(q.Get("slug")), "/"); slug != "" {
		if locale == "" {
			var ok bool
			locale, ok = h.resolveContentLocale(w, "")
			if !ok {
				return
			}
		}
		p, err := h.Posts.GetBySlugInLocale(locale, slug, postType, false)
		if err != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to load content", err)
			return
		}
		items := []*content.Post{}
		if p != nil && (groupID == "" || p.TranslationGroupID == groupID) && canReadPost(u, k, postType, p) {
			items = append(items, p)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": toPostDTOs(items),
			"meta": map[string]any{"total": len(items), "page": 1, "limit": limit},
		})
		return
	}

	offset := (page - 1) * limit
	status := strings.TrimSpace(q.Get("status"))
	authorID := ""
	canReadAny := auth.Can(u, postType+"s:edit_any") && (k == nil || k.Allows(postType+"s:edit_any"))
	// Callers without edit_any can only list their own non-published content
	if !canReadAny && status != "published" {
		authorID = u.ID
	}

	items, total, err := h.Posts.List(content.PostFilter{
		Locale:             locale,
		TranslationGroupID: groupID,
		PostType:           postType,
		Status:             status,
		AuthorID:           authorID,
		Query:              strings.TrimSpace(q.Get("q")),
		PublicSearch:       !canReadAny,
		Limit:              limit,
		Offset:             offset,
	})
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to list content", err)
		return
	}
	visible := make([]*content.Post, 0, len(items))
	filteredOut := 0
	for _, it := range items {
		if canReadPost(u, k, postType, it) {
			visible = append(visible, it)
		} else {
			filteredOut++
		}
	}
	if filteredOut > 0 && total >= filteredOut {
		total -= filteredOut
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": toPostDTOs(visible),
		"meta": map[string]any{
			"total": total,
			"page":  page,
			"limit": limit,
		},
	})
}

func (h *Handler) handleContentGet(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	p, err := h.Posts.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load "+postType, err)
		return
	}
	if p == nil || p.PostType != postType || !canReadPost(u, k, postType, p) {
		writeJSONError(w, http.StatusNotFound, postType+" not found")
		return
	}
	w.Header().Set("ETag", formatPostETag(p.Version))
	writeJSON(w, http.StatusOK, map[string]any{"data": toPostDTO(p)})
}

func (h *Handler) resolvePageParentID(payload *contentPayload, fallback, locale string) (string, int, string) {
	if payload.ParentID != nil {
		return strings.TrimSpace(*payload.ParentID), 0, ""
	}
	if payload.ParentSlug != nil {
		ps := strings.Trim(strings.TrimSpace(*payload.ParentSlug), "/")
		if ps == "" {
			return "", 0, ""
		}
		parent, err := h.Posts.GetBySlugInLocale(locale, ps, "page", false)
		if err != nil {
			return "", http.StatusInternalServerError, core.PublicError(h.Config, "failed to resolve parent page", err)
		}
		if parent == nil {
			return "", http.StatusUnprocessableEntity, "parent_slug not found: " + ps
		}
		return parent.ID, 0, ""
	}
	return fallback, 0, ""
}

func (h *Handler) filterBodyForUser(u *auth.User, k *auth.APIKey, body string) string {
	hasCap := func(cap string) bool {
		if !auth.Can(u, cap) {
			return false
		}
		if k != nil && !k.Allows(cap) {
			return false
		}
		return true
	}
	if !hasCap("content:unfiltered_html") {
		var lookup func(string) string
		if h.Components != nil {
			lookup = h.Components.RequiredCapability
		}
		var allowedHosts []string
		if h.Site != nil {
			allowedHosts = content.ParseEmbedAllowedHosts(h.Site.Info().EmbedAllowedHosts)
		}
		body, _ = content.FilterUnsafeBlocksWithHosts(body, lookup, hasCap, allowedHosts)
	}
	return body
}

func (h *Handler) handleContentCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	var payload contentPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}

	// Idempotent upsert when (external_source, external_id) matches an existing item.
	extSrc := strings.TrimSpace(strVal(payload.ExternalSource))
	extID := strings.TrimSpace(strVal(payload.ExternalID))
	if extSrc != "" && extID != "" {
		existing, err := h.Posts.GetByExternalID(extSrc, extID)
		if err != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to check existing content", err)
			return
		}
		if existing != nil {
			h.handleExternalRefUpsert(w, r, u, k, postType, existing, &payload)
			return
		}
	}

	title := strings.TrimSpace(strVal(payload.Title))
	if title == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "title is required")
		return
	}
	var warnings []string
	status := strings.TrimSpace(strVal(payload.Status))
	if status == "" {
		status = "draft"
	}
	if (status == "published" || status == "scheduled") && (!auth.CanPublishContent(u, postType) || !k.Allows(postType+"s:publish")) {
		warnings = append(warnings, fmt.Sprintf(`status downgraded from %q to "draft": missing required scope %q`, status, postType+"s:publish"))
		status = "draft"
	}
	if status == "trash" {
		warnings = append(warnings, `status "trash" is not allowed on create and was downgraded to "draft"`)
		status = "draft"
	}

	if countBodyFormats(&payload) > 1 {
		writeJSONError(w, http.StatusUnprocessableEntity, "specify only one of body, body_html, or body_markdown")
		return
	}

	body := ""
	bodyMarkdown := ""
	if payload.Body != nil {
		body = *payload.Body
	} else if payload.BodyHTML != nil {
		body = content.HTMLToTiptapJSON(*payload.BodyHTML)
	} else if payload.BodyMarkdown != nil {
		bodyMarkdown = *payload.BodyMarkdown
		body = content.MarkdownToTiptapJSON(*payload.BodyMarkdown)
	}
	body = h.filterBodyForUser(u, k, body)

	locale, ok := h.resolveContentLocale(w, strVal(payload.Locale))
	if !ok {
		return
	}
	parentID := ""
	if postType == "page" {
		var code int
		var errMsg string
		parentID, code, errMsg = h.resolvePageParentID(&payload, "", locale)
		if code != 0 {
			writeJSONError(w, code, errMsg)
			return
		}
	}
	sortOrder := 0
	if payload.SortOrder != nil {
		sortOrder = *payload.SortOrder
	}

	valCode, valErr := h.validateContentInput(
		postType, "", status, parentID, locale,
		strVal(payload.PublishedAt), strVal(payload.ScheduledAt),
		payload.CategoryIDs, payload.TagIDs, isValidateOnly(r),
	)
	if valCode != 0 {
		writeJSONError(w, valCode, valErr)
		return
	}

	if isValidateOnly(r) {
		if !h.validatePostTranslation(w, u, k, nil, content.PostInput{
			PostType: postType, Locale: locale, Slug: strVal(payload.Slug), Title: title,
			ParentID: parentID, TranslationGroupID: strVal(payload.TranslationGroupID), StrictSlug: payload.Slug != nil,
		}) {
			return
		}
		resp := map[string]any{
			"valid":     true,
			"operation": "create",
			"post_type": postType,
			"status":    status,
		}
		if len(warnings) > 0 {
			resp["warnings"] = warnings
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	created, err := h.Posts.CreateContext(content.WithPostEventSource(r.Context(), content.PostSourceAPI), content.PostInput{
		Locale:             locale,
		TranslationGroupID: strVal(payload.TranslationGroupID),
		StrictSlug:         payload.Slug != nil || payload.Locale != nil || payload.TranslationGroupID != nil,
		PostType:           postType,
		Title:              title,
		Slug:               strVal(payload.Slug),
		Body:               body,
		BodyMarkdown:       bodyMarkdown,
		Excerpt:            strVal(payload.Excerpt),
		ParentID:           parentID,
		SortOrder:          sortOrder,
		Template:           strings.TrimSpace(strVal(payload.Template)),
		Layout:             strings.TrimSpace(strVal(payload.Layout)),
		Status:             status,
		AuthorID:           u.ID,
		PublishedAt:        core.NormalizeUTCTimestamp(strVal(payload.PublishedAt)),
		ScheduledAt:        core.NormalizeUTCTimestamp(strVal(payload.ScheduledAt)),
		CategoryIDs:        payload.CategoryIDs,
		TagIDs:             payload.TagIDs,
		OGImageID:          strVal(payload.OGImageID),
		SEOTitle:           strVal(payload.SEOTitle),
		MetaDescription:    strVal(payload.MetaDescription),
		CanonicalURL:       core.SanitizeLinkURL(strVal(payload.CanonicalURL)),
		Robots:             strings.TrimSpace(strVal(payload.Robots)),
		ExternalSource:     extSrc,
		ExternalID:         extID,
		ExternalURL:        core.SanitizeLinkURL(strVal(payload.ExternalURL)),
		SaveRevision:       true,
	})
	var dupErr *content.DuplicateExternalRefError
	if errors.As(err, &dupErr) && dupErr.Existing != nil {
		h.handleExternalRefUpsert(w, r, u, k, postType, dupErr.Existing, &payload)
		return
	}
	if created != nil {
		h.recordAudit(u, k, postType, created.ID, "create", map[string]any{
			"slug":    created.Slug,
			"title":   created.Title,
			"status":  created.Status,
			"version": created.Version,
		})
	}
	if h.writeContentLocaleError(w, u, k, err) {
		return
	}
	h.writePostSaveResponseWithWarnings(w, http.StatusCreated, created, err, false, warnings)
}

// validateContentInput runs shared side-effect-free validation for both validate_only=1
// and real create/update writes so dry validation matches actual persistence behavior.
func (h *Handler) validateContentInput(
	postType, existingID, status, parentID, locale, publishedAt, scheduledAt string,
	categoryIDs, tagIDs []string, strictTaxonomies bool,
) (int, string) {
	switch status {
	case "", "draft", "published", "scheduled", "trash":
	default:
		return http.StatusUnprocessableEntity, "invalid status: " + status
	}

	if postType == "page" && strings.TrimSpace(parentID) != "" {
		pid := strings.TrimSpace(parentID)
		if existingID != "" && pid == existingID {
			return http.StatusUnprocessableEntity, "page cannot be its own parent"
		}
		parent, err := h.Posts.GetByID(pid)
		if err != nil {
			return http.StatusInternalServerError, core.PublicError(h.Config, "failed to verify parent page", err)
		}
		if parent == nil || parent.PostType != "page" || parent.Locale != locale {
			return http.StatusUnprocessableEntity, "parent_id not found: " + pid
		}
	}

	if raw := strings.TrimSpace(publishedAt); raw != "" {
		if _, err := core.ParseTime(raw); err != nil {
			return http.StatusUnprocessableEntity, "invalid published_at timestamp: " + raw
		}
	}
	if raw := strings.TrimSpace(scheduledAt); raw != "" {
		if _, err := core.ParseTime(raw); err != nil {
			return http.StatusUnprocessableEntity, "invalid scheduled_at timestamp: " + raw
		}
	}

	if strictTaxonomies && h.Categories != nil {
		for _, cid := range categoryIDs {
			cid = strings.TrimSpace(cid)
			if cid == "" {
				continue
			}
			c, err := h.Categories.GetByID(cid)
			if err != nil {
				return http.StatusInternalServerError, core.PublicError(h.Config, "failed to verify category", err)
			}
			if c == nil {
				return http.StatusUnprocessableEntity, "category_id not found: " + cid
			}
			if c.Locale != locale {
				return http.StatusUnprocessableEntity, "category must have the same language as the content"
			}
		}
	}

	if strictTaxonomies && h.Tags != nil {
		for _, tid := range tagIDs {
			tid = strings.TrimSpace(tid)
			if tid == "" {
				continue
			}
			tg, err := h.Tags.GetByID(tid)
			if err != nil {
				return http.StatusInternalServerError, core.PublicError(h.Config, "failed to verify tag", err)
			}
			if tg == nil {
				return http.StatusUnprocessableEntity, "tag_id not found: " + tid
			}
			if tg.Locale != locale {
				return http.StatusUnprocessableEntity, "tag must have the same language as the content"
			}
		}
	}

	return 0, ""
}

func (h *Handler) handleContentUpdate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	existing, err := h.Posts.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load "+postType, err)
		return
	}
	if existing == nil || existing.PostType != postType {
		writeJSONError(w, http.StatusNotFound, postType+" not found")
		return
	}

	var payload contentPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}
	expectedVersion, ok := expectedVersionFromIfMatch(r.Header.Get("If-Match"), existing.Version)
	if !ok {
		writePreconditionFailed(w, existing.Version)
		return
	}
	h.applyContentUpdate(w, r, u, k, postType, existing, &payload, false, expectedVersion)
}

func (h *Handler) applyContentUpdate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string, existing *content.Post, payload *contentPayload, isUpsert bool, expectedVersion int) {
	if !canEditWithKey(u, k, postType, existing.AuthorID) {
		reqScope := postType + "s:edit_any"
		if existing.AuthorID != "" && existing.AuthorID == u.ID {
			reqScope = postType + "s:edit_own"
		}
		writeForbiddenScope(w, "cannot edit this "+postType, reqScope)
		return
	}

	title := existing.Title
	if payload.Title != nil {
		title = strings.TrimSpace(*payload.Title)
	}
	slug := existing.Slug
	if payload.Slug != nil {
		slug = strings.TrimSpace(*payload.Slug)
	}
	if countBodyFormats(payload) > 1 {
		writeJSONError(w, http.StatusUnprocessableEntity, "specify only one of body, body_html, or body_markdown")
		return
	}

	body := existing.Body
	bodyMarkdown := existing.BodyMarkdown
	if payload.Body != nil {
		body = *payload.Body
		bodyMarkdown = ""
	} else if payload.BodyHTML != nil {
		body = content.HTMLToTiptapJSON(*payload.BodyHTML)
		bodyMarkdown = ""
	} else if payload.BodyMarkdown != nil {
		bodyMarkdown = *payload.BodyMarkdown
		body = content.MarkdownToTiptapJSON(*payload.BodyMarkdown)
	}
	body = h.filterBodyForUser(u, k, body)
	excerpt := existing.Excerpt
	if payload.Excerpt != nil {
		excerpt = *payload.Excerpt
	}
	locale := existing.Locale
	if strings.TrimSpace(strVal(payload.Locale)) != "" {
		var ok bool
		locale, ok = h.resolveContentLocale(w, *payload.Locale)
		if !ok {
			return
		}
	}
	parentID := existing.ParentID
	if postType == "page" {
		var code int
		var errMsg string
		parentID, code, errMsg = h.resolvePageParentID(payload, existing.ParentID, locale)
		if code != 0 {
			writeJSONError(w, code, errMsg)
			return
		}
	}
	sortOrder := existing.SortOrder
	if payload.SortOrder != nil {
		sortOrder = *payload.SortOrder
	}
	template := existing.Template
	if payload.Template != nil {
		template = strings.TrimSpace(*payload.Template)
	}
	layout := existing.Layout
	if payload.Layout != nil {
		layout = strings.TrimSpace(*payload.Layout)
	}
	canonicalURL := existing.CanonicalURL
	if payload.CanonicalURL != nil {
		canonicalURL = core.SanitizeLinkURL(*payload.CanonicalURL)
	}
	robots := existing.Robots
	if payload.Robots != nil {
		robots = strings.TrimSpace(*payload.Robots)
	}
	status := existing.Status
	if payload.Status != nil {
		nextStatus := strings.TrimSpace(*payload.Status)
		if nextStatus == "trash" && existing.Status != "trash" {
			delPerm := postType + "s:delete_any"
			if existing.AuthorID == u.ID && postType == "post" {
				delPerm = "posts:delete_own"
			}
			if !auth.CanDeleteContent(u, postType, existing.AuthorID) || (!k.Allows(delPerm) && !k.Allows(postType+"s:delete_any")) {
				writeForbiddenScope(w, "cannot trash this "+postType, delPerm)
				return
			}
		}
		status = nextStatus
	}
	if !auth.CanModifyPublishedContent(u, k, postType, existing.Status, status) {
		writeForbiddenScope(w, "cannot publish or modify live "+postType, postType+"s:publish")
		return
	}

	catIDs := payload.CategoryIDs
	if catIDs == nil {
		for _, c := range existing.Categories {
			catIDs = append(catIDs, c.ID)
		}
	}
	tagIDs := payload.TagIDs
	if tagIDs == nil {
		for _, tg := range existing.Tags {
			tagIDs = append(tagIDs, tg.ID)
		}
	}

	extSrc := strings.TrimSpace(strVal(payload.ExternalSource))
	extID := strings.TrimSpace(strVal(payload.ExternalID))
	extURL := core.SanitizeLinkURL(strVal(payload.ExternalURL))

	publishedAt := core.NormalizeUTCTimestamp(coalescePtr(payload.PublishedAt, existing.PublishedAt))
	scheduledAt := core.NormalizeUTCTimestamp(coalescePtr(payload.ScheduledAt, existing.ScheduledAt))

	valCode, valErr := h.validateContentInput(
		postType, existing.ID, status, parentID, locale,
		publishedAt, scheduledAt,
		catIDs, tagIDs, isValidateOnly(r),
	)
	if valCode != 0 {
		writeJSONError(w, valCode, valErr)
		return
	}

	if isValidateOnly(r) {
		if !h.validatePostTranslation(w, u, k, existing, content.PostInput{
			PostType: postType, Locale: locale, Slug: slug, Title: title, ParentID: parentID,
			TranslationGroupID: strVal(payload.TranslationGroupID),
			StrictSlug:         payload.Slug != nil || payload.Locale != nil || payload.TranslationGroupID != nil,
		}) {
			return
		}
		resp := map[string]any{
			"valid":           true,
			"operation":       "update",
			"id":              existing.ID,
			"current_version": existing.Version,
			"current_etag":    formatPostETag(existing.Version),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	updated, err := h.Posts.UpdateContext(content.WithPostEventSource(r.Context(), content.PostSourceAPI), existing.ID, content.PostInput{
		Locale:             strVal(payload.Locale),
		TranslationGroupID: strVal(payload.TranslationGroupID),
		StrictSlug:         payload.Slug != nil || payload.Locale != nil || payload.TranslationGroupID != nil,
		PostType:           postType,
		Title:              title,
		Slug:               slug,
		Body:               body,
		BodyMarkdown:       bodyMarkdown,
		Excerpt:            excerpt,
		ParentID:           parentID,
		SortOrder:          sortOrder,
		Template:           template,
		Layout:             layout,
		Status:             status,
		AuthorID:           existing.AuthorID,
		PublishedAt:        publishedAt,
		ScheduledAt:        scheduledAt,
		CategoryIDs:        catIDs,
		TagIDs:             tagIDs,
		OGImageID:          coalescePtr(payload.OGImageID, existing.OGImageID),
		SEOTitle:           coalescePtr(payload.SEOTitle, existing.SEOTitle),
		MetaDescription:    coalescePtr(payload.MetaDescription, existing.MetaDescription),
		CanonicalURL:       canonicalURL,
		Robots:             robots,
		ExternalSource:     extSrc,
		ExternalID:         extID,
		ExternalURL:        extURL,
		SetExternalSource:  payload.ExternalSource != nil,
		SetExternalID:      payload.ExternalID != nil,
		SetExternalURL:     payload.ExternalURL != nil,
		SaveRevision:       true,
		ExpectedVersion:    expectedVersion,
	})
	if errors.Is(err, content.ErrVersionConflict) {
		latestVer := existing.Version
		if latest, loadErr := h.Posts.GetByID(existing.ID); loadErr == nil && latest != nil {
			latestVer = latest.Version
		}
		writePreconditionFailed(w, latestVer)
		return
	}
	var dupRefErr *content.DuplicateExternalRefError
	if errors.As(err, &dupRefErr) {
		writeJSONError(w, http.StatusConflict, "external_id already belongs to another item")
		return
	}
	if updated != nil {
		h.recordAudit(u, k, postType, updated.ID, "update", map[string]any{
			"slug":         updated.Slug,
			"title":        updated.Title,
			"status":       updated.Status,
			"from_version": existing.Version,
			"to_version":   updated.Version,
			"upserted":     isUpsert,
		})
	}
	if h.writeContentLocaleError(w, u, k, err) {
		return
	}
	h.writePostSaveResponseWithWarnings(w, http.StatusOK, updated, err, isUpsert, nil)
}

func countBodyFormats(payload *contentPayload) int {
	if payload == nil {
		return 0
	}
	n := 0
	if payload.Body != nil {
		n++
	}
	if payload.BodyHTML != nil {
		n++
	}
	if payload.BodyMarkdown != nil {
		n++
	}
	return n
}

func (h *Handler) handleExternalRefUpsert(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string, existing *content.Post, payload *contentPayload) {
	if existing.PostType != postType {
		writeJSONError(w, http.StatusConflict, "external_id already belongs to a "+existing.PostType)
		return
	}
	reqLocale, ok := h.resolveContentLocale(w, strVal(payload.Locale))
	if !ok {
		return
	}
	if existing.Locale != "" && reqLocale != "" && existing.Locale != reqLocale {
		writeJSONError(w, http.StatusConflict, "external_id already belongs to locale "+existing.Locale)
		return
	}
	h.applyContentUpdate(w, r, u, k, postType, existing, payload, true, 0)
}

func (h *Handler) writePostSaveResponse(w http.ResponseWriter, status int, post *content.Post, err error) {
	h.writePostSaveResponseWithWarnings(w, status, post, err, false, nil)
}

func (h *Handler) writePostSaveResponseWithWarnings(w http.ResponseWriter, status int, post *content.Post, err error, upserted bool, warnings []string) {
	var partial *content.PartialPostSaveError
	if err != nil && !errors.As(err, &partial) {
		h.writeInternalError(w, http.StatusBadRequest, "failed to save content", err)
		return
	}
	if post != nil {
		w.Header().Set("ETag", formatPostETag(post.Version))
	}
	response := map[string]any{"data": toPostDTO(post)}
	if upserted {
		response["upserted"] = true
	}
	allWarnings := append([]string(nil), warnings...)
	if partial != nil {
		response["saved_id"] = partial.PostID
		allWarnings = append(allWarnings, core.PublicError(h.Config, "content saved with partial reload warning", partial))
	}
	if len(allWarnings) > 0 {
		response["warnings"] = allWarnings
	}
	writeJSON(w, status, response)
}

func (h *Handler) handleContentDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	existing, err := h.Posts.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load "+postType, err)
		return
	}
	if existing == nil || existing.PostType != postType {
		writeJSONError(w, http.StatusNotFound, postType+" not found")
		return
	}
	delPerm := postType + "s:delete_any"
	if existing.AuthorID == u.ID && postType == "post" {
		delPerm = "posts:delete_own"
	}
	if !auth.CanDeleteContent(u, postType, existing.AuthorID) {
		writeForbiddenScope(w, "cannot delete this "+postType, delPerm)
		return
	}
	if !k.Allows(delPerm) && !k.Allows(postType+"s:delete_any") {
		writeForbiddenScope(w, "api key lacks delete permission", delPerm)
		return
	}

	if r.URL.Query().Get("force") == "1" {
		err = h.Posts.DeleteContext(content.WithPostEventSource(r.Context(), content.PostSourceAPI), id)
	} else {
		err = h.Posts.TrashContext(content.WithPostEventSource(r.Context(), content.PostSourceAPI), id)
	}
	if err != nil {
		message := "failed to delete " + postType
		if errors.Is(err, content.ErrPostDeleteCleanup) {
			message = "content deleted, but SEO cleanup failed"
		}
		h.writeInternalError(w, http.StatusInternalServerError, message, err)
		return
	}
	action := "trash"
	if r.URL.Query().Get("force") == "1" {
		action = "delete"
	}
	h.recordAudit(u, k, postType, id, action, map[string]any{
		"slug":  existing.Slug,
		"title": existing.Title,
	})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

type categoryPayload struct {
	Locale      string `json:"locale"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
	ParentID    string `json:"parent_id"`
	SortOrder   int    `json:"sort_order"`
}

func writeTermList[T any, D any](
	h *Handler,
	w http.ResponseWriter,
	r *http.Request,
	getBySlug func(string, string) (*T, error),
	listAll func(string) ([]*T, error),
	convert func([]*T) []*D,
) {
	locale := strings.TrimSpace(r.URL.Query().Get("locale"))
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	if locale != "" || slug != "" {
		var ok bool
		locale, ok = h.resolveContentLocale(w, locale)
		if !ok {
			return
		}
	}
	if slug != "" {
		item, err := getBySlug(locale, slug)
		if err != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to load term", err)
			return
		}
		items := []*T{}
		if item != nil {
			items = append(items, item)
		}
		dtos := convert(items)
		writeJSON(w, http.StatusOK, map[string]any{
			"data": dtos,
			"meta": map[string]any{"total": len(dtos), "page": 1, "limit": len(dtos)},
		})
		return
	}
	items, err := listAll(locale)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to list terms", err)
		return
	}
	dtos := convert(items)
	writeJSON(w, http.StatusOK, map[string]any{
		"data": dtos,
		"meta": map[string]any{"total": len(dtos), "page": 1, "limit": len(dtos)},
	})
}

func writeTermDelete[T any](h *Handler, w http.ResponseWriter, r *http.Request, label string, getByID func(string) (*T, error), del func(string) error) {
	id := r.PathValue("id")
	existing, err := getByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load "+label, err)
		return
	}
	if existing == nil {
		writeJSONError(w, http.StatusNotFound, label+" not found")
		return
	}
	if err := del(id); err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to delete "+label, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (h *Handler) handleCategoryList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []*CategoryDTO{},
			"meta": map[string]any{"total": 0, "page": 1, "limit": 0},
		})
		return
	}
	writeTermList(h, w, r, h.Categories.GetBySlugInLocale, h.Categories.ListInLocale, toCategoryDTOs)
}

func (h *Handler) handleCategoryCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSONError(w, http.StatusNotFound, "categories service unavailable")
		return
	}
	var payload categoryPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "name is required")
		return
	}
	slug := strings.TrimSpace(payload.Slug)
	lookupSlug := content.Slugify(name, "category")
	if slug != "" {
		lookupSlug = content.Slugify(slug, "category")
	}
	locale, ok := h.resolveContentLocale(w, payload.Locale)
	if !ok {
		return
	}
	existing, err := h.Categories.GetBySlugInLocale(locale, lookupSlug)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load category", err)
		return
	}
	if existing != nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": toCategoryDTO(existing), "existing": true})
		return
	}
	created, err := h.Categories.CreateInLocale(locale, name, slug, strings.TrimSpace(payload.Description), strings.TrimSpace(payload.ParentID), payload.SortOrder)
	if err != nil {
		h.writeInternalError(w, http.StatusBadRequest, "failed to create category", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": toCategoryDTO(created)})
}

func (h *Handler) handleCategoryDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSONError(w, http.StatusNotFound, "categories service unavailable")
		return
	}
	writeTermDelete(h, w, r, "category", h.Categories.GetByID, h.Categories.Delete)
}

type tagPayload struct {
	Locale string `json:"locale"`
	Name   string `json:"name"`
	Slug   string `json:"slug"`
}

func (h *Handler) handleTagList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []*TagDTO{},
			"meta": map[string]any{"total": 0, "page": 1, "limit": 0},
		})
		return
	}
	writeTermList(h, w, r, h.Tags.GetBySlugInLocale, h.Tags.ListInLocale, toTagDTOs)
}

func (h *Handler) handleTagCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSONError(w, http.StatusNotFound, "tags service unavailable")
		return
	}
	var payload tagPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "name is required")
		return
	}
	slug := strings.TrimSpace(payload.Slug)
	lookupSlug := content.Slugify(name, "tag")
	if slug != "" {
		lookupSlug = content.Slugify(slug, "tag")
	}
	locale, ok := h.resolveContentLocale(w, payload.Locale)
	if !ok {
		return
	}
	existing, err := h.Tags.GetBySlugInLocale(locale, lookupSlug)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load tag", err)
		return
	}
	if existing != nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": toTagDTO(existing), "existing": true})
		return
	}
	created, err := h.Tags.CreateInLocale(locale, name, slug)
	if err != nil {
		h.writeInternalError(w, http.StatusBadRequest, "failed to create tag", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": toTagDTO(created)})
}

func (h *Handler) handleTagDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSONError(w, http.StatusNotFound, "tags service unavailable")
		return
	}
	writeTermDelete(h, w, r, "tag", h.Tags.GetByID, h.Tags.Delete)
}

func (h *Handler) handleMediaList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 24
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	items, total, err := h.Media.List(q.Get("q"), q.Get("type"), limit, (page-1)*limit, core.BasePath(r.Context()))
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to list media", err)
		return
	}
	if items == nil {
		items = []*media.Item{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": toMediaDTOs(items),
		"meta": map[string]any{"total": total, "page": page, "limit": limit},
	})
}

func (h *Handler) handleMediaGet(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	item, err := h.Media.GetByID(r.PathValue("id"), core.BasePath(r.Context()))
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load media", err)
		return
	}
	if item == nil {
		writeJSONError(w, http.StatusNotFound, "media not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": toMediaDTO(item)})
}

func (h *Handler) handleMediaUpload(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	maxBytes := int64(16 << 20)
	if h.Config != nil && h.Config.UploadMaxBytes > 0 {
		maxBytes = h.Config.UploadMaxBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "multipart form required")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "form field 'file' is required")
		return
	}
	defer f.Close()

	tags, err := media.NormalizeTags(r.MultipartForm.Value["tags"])
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	item, err := h.Media.UploadContext(r.Context(), hdr.Filename, f, u.ID, core.BasePath(r.Context()))
	if err != nil {
		if media.IsClientUploadError(err) {
			writeJSONError(w, media.UploadStatusCode(err), err.Error())
			return
		}
		h.writeInternalError(w, http.StatusBadRequest, "media upload failed", err)
		return
	}
	response := map[string]any{}
	h.attachMediaTags(r, response, item, tags)
	response["data"] = toMediaDTO(item)
	writeJSON(w, http.StatusCreated, response)
}

type mediaImportPayload struct {
	Tags           []string `json:"tags"`
	SourceURL      string   `json:"source_url"`
	Filename       string   `json:"filename"`
	AltText        string   `json:"alt_text"`
	Caption        string   `json:"caption"`
	ExternalSource string   `json:"external_source"`
	ExternalID     string   `json:"external_id"`
}

func (h *Handler) handleMediaImport(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	var payload mediaImportPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}
	if strings.TrimSpace(payload.SourceURL) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "source_url is required")
		return
	}
	tags, err := media.NormalizeTags(payload.Tags)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	res, err := h.Media.ImportFromURL(r.Context(), media.ImportURLOptions{
		SourceURL:      payload.SourceURL,
		Filename:       payload.Filename,
		AltText:        payload.AltText,
		Caption:        payload.Caption,
		UploadedBy:     u.ID,
		BasePath:       core.BasePath(r.Context()),
		ExternalSource: payload.ExternalSource,
		ExternalID:     payload.ExternalID,
		HTTPClient:     h.MediaImportHTTPClient,
	})
	if err != nil {
		h.writeInternalError(w, http.StatusBadRequest, "media import failed", err)
		return
	}
	status := http.StatusCreated
	if res.Deduplicated {
		status = http.StatusOK
	}
	response := map[string]any{"deduplicated": res.Deduplicated}
	h.attachMediaTags(r, response, res.Item, tags)
	response["data"] = toMediaDTO(res.Item)
	writeJSON(w, status, response)
}

func (h *Handler) attachMediaTags(r *http.Request, response map[string]any, item *media.Item, tags []string) {
	if err := h.Media.AddTags(r.Context(), item, tags, media.TagSourceManual); err != nil {
		response["warnings"] = []string{core.PublicError(h.Config, "Media saved, but its tags could not be saved or loaded.", err)}
		response["saved_id"] = item.ID
	}
}

func (h *Handler) handleMediaDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	id := r.PathValue("id")
	item, err := h.Media.GetByID(id, core.BasePath(r.Context()))
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load media", err)
		return
	}
	if item == nil {
		writeJSONError(w, http.StatusNotFound, "media not found")
		return
	}
	canManageAny := auth.Can(u, "media:manage_any") && k.Allows("media:manage_any")
	canDeleteOwn := auth.Can(u, "media:delete_own") && k.Allows("media:delete_own") && item.UploadedBy != "" && item.UploadedBy == u.ID
	if !canManageAny && !canDeleteOwn {
		writeForbiddenScope(w, "cannot delete media uploaded by another user", "media:manage_any")
		return
	}
	if err := h.Media.Delete(id); err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to delete media", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, classifyAPIError(status, msg))
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func coalescePtr(p *string, fallback string) string {
	if p == nil {
		return fallback
	}
	return *p
}

// handleSourceRevalidate invalidates (and optionally warms) a single external source cache.
// Authenticated by the per-source revalidate_secret via Authorization: Bearer, X-Revalidate-Secret,
// or X-Webhook-Secret headers (query-string ?secret= is intentionally disallowed to prevent log/Referer leaks).
func (h *Handler) handleSourceRevalidate(w http.ResponseWriter, r *http.Request) {
	if !h.getRevalidateLimiter().Allow(core.ClientIP(r)) {
		writeJSONError(w, http.StatusTooManyRequests, "Too many requests")
		return
	}
	if h.External == nil {
		writeJSONError(w, http.StatusNotFound, "External sources service unavailable")
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	src, err := h.External.GetBySlug(slug)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "Failed to load external source", err)
		return
	}
	// Unified 401 response for missing slug, disabled webhook, or invalid secret to prevent source enumeration.
	provided := extractRevalidateSecret(r)
	if src == nil || !src.HasRevalidateSecret() || !external.VerifyRevalidateSecret(src, provided) {
		writeJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	warm := strings.EqualFold(r.URL.Query().Get("warm"), "1") || strings.EqualFold(r.URL.Query().Get("warm"), "true")
	if !warm && r.Body != nil {
		var body struct {
			Warm bool `json:"warm"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err == nil && body.Warm {
			warm = true
		}
	}

	if warm {
		count, warmErr := h.External.WarmSourceContext(r.Context(), src.Slug)
		if warmErr != nil {
			h.writeInternalError(w, http.StatusBadGateway, "Revalidate warm failed", warmErr)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"slug":   src.Slug,
			"warmed": true,
			"items":  count,
		})
		return
	}

	h.External.ClearSourceCache(src.Slug)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"slug":   src.Slug,
		"warmed": false,
	})
}

func extractRevalidateSecret(r *http.Request) string {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); authz != "" {
		if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
			return strings.TrimSpace(authz[7:])
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Revalidate-Secret")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("X-Webhook-Secret")); v != "" {
		return v
	}
	return ""
}

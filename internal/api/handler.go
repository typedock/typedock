package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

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
	Auth        *auth.Service
	Site        *content.SiteService
	Posts       *content.PostService
	Categories  *content.CategoryService
	Tags        *content.TagService
	Media       *media.Service
	ThemeLoader *theme.Loader
	Components  *component.Registry
	External    *external.Service
	// MediaImportHTTPClient optionally overrides the HTTP client for POST /api/v1/media/import (tests only).
	// When nil (default), SSRF protection and core.NewSafeHTTPClient are always enforced.
	MediaImportHTTPClient *http.Client
}

// Register mounts all /api/v1/* endpoints onto mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1", h.handleRoot)
	mux.HandleFunc("GET /api/v1/manifest", h.handleManifest)

	// Posts
	mux.HandleFunc("GET /api/v1/posts", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentList(w, r, "post")
	}))
	mux.HandleFunc("POST /api/v1/posts", h.withAPIKey("posts:create", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentCreate(w, r, u, k, "post")
	}))
	mux.HandleFunc("GET /api/v1/posts/{id}", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentGet(w, r, "post")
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
		h.handleContentList(w, r, "page")
	}))
	mux.HandleFunc("POST /api/v1/pages", h.withAPIKey("pages:create", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentCreate(w, r, u, k, "page")
	}))
	mux.HandleFunc("GET /api/v1/pages/{id}", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentGet(w, r, "page")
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
			writeJSONError(w, http.StatusForbidden, "Insufficient permissions for "+perm)
			return
		}
		fn(w, r, u, key)
	}
}

func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":    "TypeDock REST API",
		"version": "v1",
		"runtime": core.Version,
		"endpoints": map[string]string{
			"manifest":     core.URL(r.Context(), "/api/v1/manifest"),
			"posts":        core.URL(r.Context(), "/api/v1/posts"),
			"pages":        core.URL(r.Context(), "/api/v1/pages"),
			"categories":   core.URL(r.Context(), "/api/v1/categories"),
			"tags":         core.URL(r.Context(), "/api/v1/tags"),
			"media":        core.URL(r.Context(), "/api/v1/media"),
			"media_import": core.URL(r.Context(), "/api/v1/media/import"),
		},
	})
}

func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request) {
	info := h.Site.Info()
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
			"posts_archive_slug":  info.PostsArchiveSlug,
			"active_theme":        activeTheme,
			"components":          compTypes,
			"component_schemas":   compSchemas,
			"page_templates":      pageTemplates,
			"post_templates":      postTemplates,
			"embed_allowed_hosts": embedHosts,
			"endpoints": map[string]string{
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
	Title           *string  `json:"title"`
	Slug            *string  `json:"slug"`
	Body            *string  `json:"body"`
	BodyHTML        *string  `json:"body_html"`
	BodyMarkdown    *string  `json:"body_markdown"`
	Excerpt         *string  `json:"excerpt"`
	ParentID        *string  `json:"parent_id"`
	ParentSlug      *string  `json:"parent_slug"`
	SortOrder       *int     `json:"sort_order"`
	Template        *string  `json:"template"`
	Layout          *string  `json:"layout"`
	Status          *string  `json:"status"`
	PublishedAt     *string  `json:"published_at"`
	ScheduledAt     *string  `json:"scheduled_at"`
	CategoryIDs     []string `json:"category_ids"`
	TagIDs          []string `json:"tag_ids"`
	OGImageID       *string  `json:"og_image_id"`
	SEOTitle        *string  `json:"seo_title"`
	MetaDescription *string  `json:"meta_description"`
	CanonicalURL    *string  `json:"canonical_url"`
	Robots          *string  `json:"robots"`
	ExternalSource  *string  `json:"external_source"`
	ExternalID      *string  `json:"external_id"`
	ExternalURL     *string  `json:"external_url"`
}

func (h *Handler) handleContentList(w http.ResponseWriter, r *http.Request, postType string) {
	q := r.URL.Query()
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
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		items := []*content.Post{}
		if p != nil && p.PostType == postType {
			items = append(items, p)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": items,
			"meta": map[string]any{"total": len(items), "page": 1, "limit": limit},
		})
		return
	}

	// Exact lookup by slug
	if slug := strings.Trim(strings.TrimSpace(q.Get("slug")), "/"); slug != "" {
		p, err := h.Posts.GetBySlug(slug, postType, false)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		items := []*content.Post{}
		if p != nil {
			items = append(items, p)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": items,
			"meta": map[string]any{"total": len(items), "page": 1, "limit": limit},
		})
		return
	}

	offset := (page - 1) * limit
	status := strings.TrimSpace(q.Get("status"))

	items, total, err := h.Posts.List(content.PostFilter{
		PostType: postType,
		Status:   status,
		Query:    strings.TrimSpace(q.Get("q")),
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []*content.Post{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": items,
		"meta": map[string]any{
			"total": total,
			"page":  page,
			"limit": limit,
		},
	})
}

func (h *Handler) handleContentGet(w http.ResponseWriter, r *http.Request, postType string) {
	id := r.PathValue("id")
	p, err := h.Posts.GetByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if p == nil || p.PostType != postType {
		writeJSONError(w, http.StatusNotFound, postType+" not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": p})
}

func (h *Handler) resolvePageParentID(payload *contentPayload, fallback string) (string, int, string) {
	if payload.ParentID != nil {
		return strings.TrimSpace(*payload.ParentID), 0, ""
	}
	if payload.ParentSlug != nil {
		ps := strings.Trim(strings.TrimSpace(*payload.ParentSlug), "/")
		if ps == "" {
			return "", 0, ""
		}
		parent, err := h.Posts.GetBySlug(ps, "page", false)
		if err != nil {
			return "", http.StatusInternalServerError, err.Error()
		}
		if parent == nil {
			return "", http.StatusUnprocessableEntity, "parent_slug not found: " + ps
		}
		return parent.ID, 0, ""
	}
	return fallback, 0, ""
}

func (h *Handler) filterBodyForUser(u *auth.User, body string) string {
	if !auth.Can(u, "content:unfiltered_html") && h.Components != nil {
		body, _ = content.FilterUnsafeBlocks(body, h.Components.RequiredCapability, func(cap string) bool {
			return auth.Can(u, cap)
		})
	}
	return body
}

func (h *Handler) handleContentCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	var payload contentPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}

	// Idempotent upsert when (external_source, external_id) matches an existing item.
	extSrc := strings.TrimSpace(strVal(payload.ExternalSource))
	extID := strings.TrimSpace(strVal(payload.ExternalID))
	if extSrc != "" && extID != "" {
		existing, err := h.Posts.GetByExternalID(extSrc, extID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if existing != nil {
			if existing.PostType != postType {
				writeJSONError(w, http.StatusConflict, "external_id already belongs to a "+existing.PostType)
				return
			}
			h.applyContentUpdate(w, u, k, postType, existing, &payload, true)
			return
		}
	}

	title := strings.TrimSpace(strVal(payload.Title))
	if title == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "title is required")
		return
	}
	status := strings.TrimSpace(strVal(payload.Status))
	if status == "" {
		status = "draft"
	}
	if (status == "published" || status == "scheduled") && (!auth.CanPublishContent(u, postType) || !k.Allows(postType+"s:publish")) {
		status = "draft"
	}

	body := strVal(payload.Body)
	if strings.TrimSpace(body) == "" && payload.BodyHTML != nil && strings.TrimSpace(*payload.BodyHTML) != "" {
		body = content.HTMLToTiptapJSON(*payload.BodyHTML)
	}
	body = h.filterBodyForUser(u, body)

	parentID := ""
	if postType == "page" {
		var code int
		var errMsg string
		parentID, code, errMsg = h.resolvePageParentID(&payload, "")
		if code != 0 {
			writeJSONError(w, code, errMsg)
			return
		}
	}
	sortOrder := 0
	if payload.SortOrder != nil {
		sortOrder = *payload.SortOrder
	}

	created, err := h.Posts.Create(content.PostInput{
		PostType:        postType,
		Title:           title,
		Slug:            strVal(payload.Slug),
		Body:            body,
		BodyMarkdown:    strVal(payload.BodyMarkdown),
		Excerpt:         strVal(payload.Excerpt),
		ParentID:        parentID,
		SortOrder:       sortOrder,
		Template:        strings.TrimSpace(strVal(payload.Template)),
		Layout:          strings.TrimSpace(strVal(payload.Layout)),
		Status:          status,
		AuthorID:        u.ID,
		PublishedAt:     strVal(payload.PublishedAt),
		ScheduledAt:     strVal(payload.ScheduledAt),
		CategoryIDs:     payload.CategoryIDs,
		TagIDs:          payload.TagIDs,
		OGImageID:       strVal(payload.OGImageID),
		SEOTitle:        strVal(payload.SEOTitle),
		MetaDescription: strVal(payload.MetaDescription),
		CanonicalURL:    core.SanitizeLinkURL(strVal(payload.CanonicalURL)),
		Robots:          strings.TrimSpace(strVal(payload.Robots)),
		SaveRevision:    true,
	})
	savedID := ""
	if created != nil {
		savedID = created.ID
	} else {
		var partial *content.PartialPostSaveError
		if errors.As(err, &partial) {
			savedID = partial.PostID
		}
	}
	if savedID != "" && (extSrc != "" || extID != "" || strVal(payload.ExternalURL) != "") {
		_ = h.Posts.SetExternalRef(savedID, extSrc, extID, core.SanitizeLinkURL(strVal(payload.ExternalURL)))
	}
	writePostSaveResponse(w, http.StatusCreated, created, err)
}

func (h *Handler) handleContentUpdate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	existing, err := h.Posts.GetByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing == nil || existing.PostType != postType {
		writeJSONError(w, http.StatusNotFound, postType+" not found")
		return
	}

	var payload contentPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	h.applyContentUpdate(w, u, k, postType, existing, &payload, false)
}

func (h *Handler) applyContentUpdate(w http.ResponseWriter, u *auth.User, k *auth.APIKey, postType string, existing *content.Post, payload *contentPayload, isUpsert bool) {
	if !auth.CanEditContent(u, postType, existing.AuthorID) {
		writeJSONError(w, http.StatusForbidden, "cannot edit this "+postType)
		return
	}
	editPerm := postType + "s:edit_any"
	if existing.AuthorID == u.ID {
		editPerm = postType + "s:edit_own"
	}
	if !k.Allows(editPerm) && !k.Allows(postType+"s:edit_any") {
		writeJSONError(w, http.StatusForbidden, "api key lacks edit permission")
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
	body := existing.Body
	if payload.Body != nil {
		body = *payload.Body
	} else if payload.BodyHTML != nil {
		body = content.HTMLToTiptapJSON(*payload.BodyHTML)
	}
	body = h.filterBodyForUser(u, body)

	bodyMarkdown := existing.BodyMarkdown
	if payload.BodyMarkdown != nil {
		bodyMarkdown = *payload.BodyMarkdown
	}
	excerpt := existing.Excerpt
	if payload.Excerpt != nil {
		excerpt = *payload.Excerpt
	}
	parentID := existing.ParentID
	if postType == "page" {
		var code int
		var errMsg string
		parentID, code, errMsg = h.resolvePageParentID(payload, existing.ParentID)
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
		if (nextStatus == "published" || nextStatus == "scheduled") && (!auth.CanPublishContent(u, postType) || !k.Allows(postType+"s:publish")) {
			writeJSONError(w, http.StatusForbidden, "cannot publish "+postType)
			return
		}
		status = nextStatus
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

	updated, err := h.Posts.Update(existing.ID, content.PostInput{
		PostType:        postType,
		Title:           title,
		Slug:            slug,
		Body:            body,
		BodyMarkdown:    bodyMarkdown,
		Excerpt:         excerpt,
		ParentID:        parentID,
		SortOrder:       sortOrder,
		Template:        template,
		Layout:          layout,
		Status:          status,
		AuthorID:        existing.AuthorID,
		PublishedAt:     coalescePtr(payload.PublishedAt, existing.PublishedAt),
		ScheduledAt:     coalescePtr(payload.ScheduledAt, existing.ScheduledAt),
		CategoryIDs:     catIDs,
		TagIDs:          tagIDs,
		OGImageID:       coalescePtr(payload.OGImageID, existing.OGImageID),
		SEOTitle:        coalescePtr(payload.SEOTitle, existing.SEOTitle),
		MetaDescription: coalescePtr(payload.MetaDescription, existing.MetaDescription),
		CanonicalURL:    canonicalURL,
		Robots:          robots,
		SaveRevision:    true,
	})
	if err == nil && (payload.ExternalSource != nil || payload.ExternalID != nil || payload.ExternalURL != nil) {
		_ = h.Posts.SetExternalRef(
			existing.ID,
			strVal(payload.ExternalSource),
			strVal(payload.ExternalID),
			core.SanitizeLinkURL(strVal(payload.ExternalURL)),
		)
	}
	writePostSaveResponseWithUpsert(w, http.StatusOK, updated, err, isUpsert)
}

// A partial save is a persisted resource, not a failed creation to retry. Keep
// its ID available even when the final reload could not populate data.
func writePostSaveResponse(w http.ResponseWriter, status int, post *content.Post, err error) {
	writePostSaveResponseWithUpsert(w, status, post, err, false)
}

func writePostSaveResponseWithUpsert(w http.ResponseWriter, status int, post *content.Post, err error, upserted bool) {
	var partial *content.PartialPostSaveError
	if err != nil && !errors.As(err, &partial) {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	response := map[string]any{"data": post}
	if upserted {
		response["upserted"] = true
	}
	if partial != nil {
		response["saved_id"] = partial.PostID
		response["warnings"] = []string{partial.Error()}
	}
	writeJSON(w, status, response)
}

func (h *Handler) handleContentDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	existing, err := h.Posts.GetByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing == nil || existing.PostType != postType {
		writeJSONError(w, http.StatusNotFound, postType+" not found")
		return
	}
	if !auth.CanDeleteContent(u, postType, existing.AuthorID) {
		writeJSONError(w, http.StatusForbidden, "cannot delete this "+postType)
		return
	}
	delPerm := postType + "s:delete_any"
	if existing.AuthorID == u.ID && postType == "post" {
		delPerm = "posts:delete_own"
	}
	if !k.Allows(delPerm) && !k.Allows(postType+"s:delete_any") {
		writeJSONError(w, http.StatusForbidden, "api key lacks delete permission")
		return
	}

	if r.URL.Query().Get("force") == "1" {
		err = h.Posts.Delete(id)
	} else {
		err = h.Posts.Trash(id)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

type categoryPayload struct {
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
	ParentID    string `json:"parent_id"`
	SortOrder   int    `json:"sort_order"`
}

func (h *Handler) handleCategoryList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": []*content.Category{}})
		return
	}
	if slug := strings.TrimSpace(r.URL.Query().Get("slug")); slug != "" {
		c, err := h.Categories.GetBySlug(slug)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		items := []*content.Category{}
		if c != nil {
			items = append(items, c)
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
		return
	}
	items, err := h.Categories.List()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []*content.Category{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) handleCategoryCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSONError(w, http.StatusNotFound, "categories service unavailable")
		return
	}
	var payload categoryPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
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
	if existing, err := h.Categories.GetBySlug(lookupSlug); err == nil && existing != nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": existing, "existing": true})
		return
	}
	created, err := h.Categories.Create(name, slug, strings.TrimSpace(payload.Description), strings.TrimSpace(payload.ParentID), payload.SortOrder)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": created})
}

func (h *Handler) handleCategoryDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSONError(w, http.StatusNotFound, "categories service unavailable")
		return
	}
	id := r.PathValue("id")
	existing, err := h.Categories.GetByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing == nil {
		writeJSONError(w, http.StatusNotFound, "category not found")
		return
	}
	if err := h.Categories.Delete(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

type tagPayload struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
}

func (h *Handler) handleTagList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": []*content.Tag{}})
		return
	}
	if slug := strings.TrimSpace(r.URL.Query().Get("slug")); slug != "" {
		tg, err := h.Tags.GetBySlug(slug)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		items := []*content.Tag{}
		if tg != nil {
			items = append(items, tg)
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
		return
	}
	items, err := h.Tags.List()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []*content.Tag{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) handleTagCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSONError(w, http.StatusNotFound, "tags service unavailable")
		return
	}
	var payload tagPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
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
	if existing, err := h.Tags.GetBySlug(lookupSlug); err == nil && existing != nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": existing, "existing": true})
		return
	}
	created, err := h.Tags.Create(name, slug)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": created})
}

func (h *Handler) handleTagDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSONError(w, http.StatusNotFound, "tags service unavailable")
		return
	}
	id := r.PathValue("id")
	existing, err := h.Tags.GetByID(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing == nil {
		writeJSONError(w, http.StatusNotFound, "tag not found")
		return
	}
	if err := h.Tags.Delete(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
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
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []*media.Item{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": items,
		"meta": map[string]any{"total": total, "page": page, "limit": limit},
	})
}

func (h *Handler) handleMediaGet(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	item, err := h.Media.GetByID(r.PathValue("id"), core.BasePath(r.Context()))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if item == nil {
		writeJSONError(w, http.StatusNotFound, "media not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": item})
}

func (h *Handler) handleMediaUpload(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	const maxBody = (32 << 20) + (1 << 20)
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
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

	item, err := h.Media.Upload(hdr.Filename, f, u.ID, core.BasePath(r.Context()))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": item})
}

type mediaImportPayload struct {
	SourceURL      string `json:"source_url"`
	Filename       string `json:"filename"`
	AltText        string `json:"alt_text"`
	Caption        string `json:"caption"`
	ExternalSource string `json:"external_source"`
	ExternalID     string `json:"external_id"`
}

func (h *Handler) handleMediaImport(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	var payload mediaImportPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	if strings.TrimSpace(payload.SourceURL) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "source_url is required")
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
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	status := http.StatusCreated
	if res.Deduplicated {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"data":         res.Item,
		"deduplicated": res.Deduplicated,
	})
}

func (h *Handler) handleMediaDelete(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	id := r.PathValue("id")
	item, err := h.Media.GetByID(id, core.BasePath(r.Context()))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if item == nil {
		writeJSONError(w, http.StatusNotFound, "media not found")
		return
	}
	canManageAny := auth.Can(u, "media:manage_any") && k.Allows("media:manage_any")
	canDeleteOwn := auth.Can(u, "media:delete_own") && k.Allows("media:delete_own") && item.UploadedBy != "" && item.UploadedBy == u.ID
	if !canManageAny && !canDeleteOwn {
		writeJSONError(w, http.StatusForbidden, "cannot delete media uploaded by another user")
		return
	}
	if err := h.Media.Delete(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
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
	writeJSON(w, status, map[string]any{"error": msg})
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
// X-Webhook-Secret, or ?secret=.
func (h *Handler) handleSourceRevalidate(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		writeJSONError(w, http.StatusNotFound, "External sources service unavailable")
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	src, err := h.External.GetBySlug(slug)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Failed to load external source")
		return
	}
	if src == nil {
		writeJSONError(w, http.StatusNotFound, "External source not found")
		return
	}
	if !src.HasRevalidateSecret() {
		writeJSONError(w, http.StatusForbidden, "Webhook revalidation is not enabled for this source")
		return
	}

	provided := extractRevalidateSecret(r)
	if !external.VerifyRevalidateSecret(src, provided) {
		writeJSONError(w, http.StatusUnauthorized, "Invalid revalidate secret")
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
			writeJSONError(w, http.StatusBadGateway, "Revalidate warm failed: "+warmErr.Error())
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
	return strings.TrimSpace(r.URL.Query().Get("secret"))
}

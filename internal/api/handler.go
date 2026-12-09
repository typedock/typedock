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

	// Media
	mux.HandleFunc("GET /api/v1/media", h.withAPIKey("media:read", h.handleMediaList))
	mux.HandleFunc("POST /api/v1/media", h.withAPIKey("media:upload", h.handleMediaUpload))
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
			"manifest": core.URL(r.Context(), "/api/v1/manifest"),
			"posts":    core.URL(r.Context(), "/api/v1/posts"),
			"pages":    core.URL(r.Context(), "/api/v1/pages"),
			"media":    core.URL(r.Context(), "/api/v1/media"),
		},
	})
}

func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request) {
	info := h.Site.Info()
	activeTheme := ""
	if h.ThemeLoader != nil {
		if m, err := h.ThemeLoader.Active(); err == nil && m != nil {
			activeTheme = m.Slug
		}
	}
	var compTypes []string
	if h.Components != nil {
		for _, c := range h.Components.List() {
			compTypes = append(compTypes, c.Type)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"cms":                "TypeDock",
			"version":            core.Version,
			"api_version":        "v1",
			"site_name":          info.Name,
			"site_description":   info.Description,
			"language":           info.Language,
			"posts_archive_slug": info.PostsArchiveSlug,
			"active_theme":       activeTheme,
			"components":         compTypes,
			"endpoints": map[string]string{
				"posts": core.URL(r.Context(), "/api/v1/posts"),
				"pages": core.URL(r.Context(), "/api/v1/pages"),
				"media": core.URL(r.Context(), "/api/v1/media"),
			},
		},
	})
}

type contentPayload struct {
	Title           *string  `json:"title"`
	Slug            *string  `json:"slug"`
	Body            *string  `json:"body"`
	BodyMarkdown    *string  `json:"body_markdown"`
	Excerpt         *string  `json:"excerpt"`
	ParentID        *string  `json:"parent_id"`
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

func (h *Handler) handleContentCreate(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	var payload contentPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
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
	if !auth.Can(u, "content:unfiltered_html") && h.Components != nil {
		body, _ = content.FilterUnsafeBlocks(body, h.Components.RequiredCapability, func(cap string) bool {
			return auth.Can(u, cap)
		})
	}

	parentID := ""
	if postType == "page" {
		parentID = strings.TrimSpace(strVal(payload.ParentID))
	}

	created, err := h.Posts.Create(content.PostInput{
		PostType:        postType,
		Title:           title,
		Slug:            strVal(payload.Slug),
		Body:            body,
		BodyMarkdown:    strVal(payload.BodyMarkdown),
		Excerpt:         strVal(payload.Excerpt),
		ParentID:        parentID,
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

	var payload contentPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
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
	}
	if !auth.Can(u, "content:unfiltered_html") && h.Components != nil {
		body, _ = content.FilterUnsafeBlocks(body, h.Components.RequiredCapability, func(cap string) bool {
			return auth.Can(u, cap)
		})
	}
	bodyMarkdown := existing.BodyMarkdown
	if payload.BodyMarkdown != nil {
		bodyMarkdown = *payload.BodyMarkdown
	}
	excerpt := existing.Excerpt
	if payload.Excerpt != nil {
		excerpt = *payload.Excerpt
	}
	parentID := existing.ParentID
	if postType == "page" && payload.ParentID != nil {
		parentID = strings.TrimSpace(*payload.ParentID)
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

	updated, err := h.Posts.Update(id, content.PostInput{
		PostType:        postType,
		Title:           title,
		Slug:            slug,
		Body:            body,
		BodyMarkdown:    bodyMarkdown,
		Excerpt:         excerpt,
		ParentID:        parentID,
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
	writePostSaveResponse(w, http.StatusOK, updated, err)
}

// A partial save is a persisted resource, not a failed creation to retry. Keep
// its ID available even when the final reload could not populate data.
func writePostSaveResponse(w http.ResponseWriter, status int, post *content.Post, err error) {
	var partial *content.PartialPostSaveError
	if err != nil && !errors.As(err, &partial) {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	response := map[string]any{"data": post}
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

package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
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
	mux.HandleFunc("PUT /api/v1/posts/{id}", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "post")
	}))
	mux.HandleFunc("PATCH /api/v1/posts/{id}", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "post")
	}))
	mux.HandleFunc("DELETE /api/v1/posts/{id}", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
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
	mux.HandleFunc("PUT /api/v1/pages/{id}", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "page")
	}))
	mux.HandleFunc("PATCH /api/v1/pages/{id}", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentUpdate(w, r, u, k, "page")
	}))
	mux.HandleFunc("DELETE /api/v1/pages/{id}", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentDelete(w, r, u, k, "page")
	}))

	// Media
	mux.HandleFunc("GET /api/v1/media", h.withAPIKey("media:read", h.handleMediaList))
	mux.HandleFunc("POST /api/v1/media", h.withAPIKey("media:upload", h.handleMediaUpload))
	mux.HandleFunc("GET /api/v1/media/{id}", h.withAPIKey("media:read", h.handleMediaGet))
	mux.HandleFunc("DELETE /api/v1/media/{id}", h.withAPIKey("media:delete_own", h.handleMediaDelete))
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
	Excerpt         *string  `json:"excerpt"`
	Status          *string  `json:"status"`
	PublishedAt     *string  `json:"published_at"`
	ScheduledAt     *string  `json:"scheduled_at"`
	CategoryIDs     []string `json:"category_ids"`
	TagIDs          []string `json:"tag_ids"`
	OGImageID       *string  `json:"og_image_id"`
	SEOTitle        *string  `json:"seo_title"`
	MetaDescription *string  `json:"meta_description"`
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

	created, err := h.Posts.Create(content.PostInput{
		PostType:        postType,
		Title:           title,
		Slug:            strVal(payload.Slug),
		Body:            body,
		Excerpt:         strVal(payload.Excerpt),
		Status:          status,
		AuthorID:        u.ID,
		PublishedAt:     strVal(payload.PublishedAt),
		ScheduledAt:     strVal(payload.ScheduledAt),
		CategoryIDs:     payload.CategoryIDs,
		TagIDs:          payload.TagIDs,
		OGImageID:       strVal(payload.OGImageID),
		SEOTitle:        strVal(payload.SEOTitle),
		MetaDescription: strVal(payload.MetaDescription),
		SaveRevision:    true,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": created})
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
	excerpt := existing.Excerpt
	if payload.Excerpt != nil {
		excerpt = *payload.Excerpt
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
		Excerpt:         excerpt,
		Status:          status,
		AuthorID:        existing.AuthorID,
		PublishedAt:     coalescePtr(payload.PublishedAt, existing.PublishedAt),
		ScheduledAt:     coalescePtr(payload.ScheduledAt, existing.ScheduledAt),
		CategoryIDs:     catIDs,
		TagIDs:          tagIDs,
		OGImageID:       coalescePtr(payload.OGImageID, existing.OGImageID),
		SEOTitle:        coalescePtr(payload.SEOTitle, existing.SEOTitle),
		MetaDescription: coalescePtr(payload.MetaDescription, existing.MetaDescription),
		SaveRevision:    true,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": updated})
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
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "multipart form required")
		return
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
	if !auth.Can(u, "media:manage_any") && item.UploadedBy != u.ID {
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

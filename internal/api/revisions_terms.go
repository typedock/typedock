package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

type categoryPatchPayload struct {
	Name        *string `json:"name"`
	Slug        *string `json:"slug"`
	Description *string `json:"description"`
	ParentID    *string `json:"parent_id"`
	SortOrder   *int    `json:"sort_order"`
}

type tagPatchPayload struct {
	Name *string `json:"name"`
	Slug *string `json:"slug"`
}

func (h *Handler) registerRevisionAndTermPatchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/posts/{id}/revisions", h.withAPIKey("posts:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentRevisionsList(w, r, u, "post")
	}))
	mux.HandleFunc("POST /api/v1/posts/{id}/revisions/{rev}/restore", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentRevisionRestore(w, r, u, k, "post")
	}))

	mux.HandleFunc("GET /api/v1/pages/{id}/revisions", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentRevisionsList(w, r, u, "page")
	}))
	mux.HandleFunc("POST /api/v1/pages/{id}/revisions/{rev}/restore", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentRevisionRestore(w, r, u, k, "page")
	}))

	mux.HandleFunc("PATCH /api/v1/categories/{id}", h.withAPIKey("categories:manage", h.handleCategoryPatch))
	mux.HandleFunc("PATCH /api/v1/tags/{id}", h.withAPIKey("tags:manage", h.handleTagPatch))
}

func (h *Handler) handleCategoryPatch(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Categories == nil {
		writeJSONError(w, http.StatusNotFound, "categories service unavailable")
		return
	}
	id := r.PathValue("id")
	existing, err := h.Categories.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load category", err)
		return
	}
	if existing == nil {
		writeJSONError(w, http.StatusNotFound, "category not found")
		return
	}

	var payload categoryPatchPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}

	name := existing.Name
	if payload.Name != nil {
		name = strings.TrimSpace(*payload.Name)
		if name == "" {
			writeJSONError(w, http.StatusUnprocessableEntity, "name cannot be empty")
			return
		}
	}
	slug := existing.Slug
	if payload.Slug != nil {
		slug = strings.TrimSpace(*payload.Slug)
	}
	desc := existing.Description
	if payload.Description != nil {
		desc = strings.TrimSpace(*payload.Description)
	}
	parentID := existing.ParentID
	if payload.ParentID != nil {
		parentID = strings.TrimSpace(*payload.ParentID)
		if parentID == id {
			writeJSONError(w, http.StatusUnprocessableEntity, "category cannot be its own parent")
			return
		}
		if parentID != "" {
			parent, perr := h.Categories.GetByID(parentID)
			if perr != nil {
				h.writeInternalError(w, http.StatusInternalServerError, "failed to verify parent category", perr)
				return
			}
			if parent == nil {
				writeJSONError(w, http.StatusUnprocessableEntity, "parent_id not found")
				return
			}
		}
	}
	sortOrder := existing.SortOrder
	if payload.SortOrder != nil {
		sortOrder = *payload.SortOrder
	}

	if err := h.Categories.Update(id, name, slug, desc, parentID, sortOrder); err != nil {
		h.writeInternalError(w, http.StatusBadRequest, "failed to update category", err)
		return
	}
	updated, err := h.Categories.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to reload category", err)
		return
	}
	h.recordAudit(u, k, "category", id, "update", map[string]any{"name": name, "slug": slug})
	writeJSON(w, http.StatusOK, map[string]any{"data": updated})
}

func (h *Handler) handleTagPatch(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Tags == nil {
		writeJSONError(w, http.StatusNotFound, "tags service unavailable")
		return
	}
	id := r.PathValue("id")
	existing, err := h.Tags.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load tag", err)
		return
	}
	if existing == nil {
		writeJSONError(w, http.StatusNotFound, "tag not found")
		return
	}

	var payload tagPatchPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, core.PublicError(h.Config, "invalid JSON payload", err))
		return
	}

	name := existing.Name
	if payload.Name != nil {
		name = strings.TrimSpace(*payload.Name)
		if name == "" {
			writeJSONError(w, http.StatusUnprocessableEntity, "name cannot be empty")
			return
		}
	}
	slug := existing.Slug
	if payload.Slug != nil {
		slug = strings.TrimSpace(*payload.Slug)
	}

	if err := h.Tags.Update(id, name, slug); err != nil {
		h.writeInternalError(w, http.StatusBadRequest, "failed to update tag", err)
		return
	}
	updated, err := h.Tags.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to reload tag", err)
		return
	}
	h.recordAudit(u, k, "tag", id, "update", map[string]any{"name": name, "slug": slug})
	writeJSON(w, http.StatusOK, map[string]any{"data": updated})
}

func (h *Handler) handleContentRevisionsList(w http.ResponseWriter, r *http.Request, u *auth.User, postType string) {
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
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, convErr := strconv.Atoi(raw)
		if convErr == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 100 {
		limit = 100
	}
	revs, err := h.Posts.ListRevisions(id, limit)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to list revisions", err)
		return
	}
	if revs == nil {
		revs = []*content.PostRevision{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": revs})
}

func (h *Handler) handleContentRevisionRestore(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	revID := r.PathValue("rev")
	existing, err := h.Posts.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load "+postType, err)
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

	rev, err := h.Posts.GetRevision(id, revID)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load revision", err)
		return
	}
	if rev == nil {
		writeJSONError(w, http.StatusNotFound, "revision not found")
		return
	}

	restored, err := h.Posts.RestoreRevisionFiltered(id, revID, u.ID, func(rawBody string) string {
		return h.filterBodyForUser(u, k, rawBody)
	})
	if err != nil {
		h.writeInternalError(w, http.StatusBadRequest, "failed to restore revision", err)
		return
	}
	if restored != nil {
		w.Header().Set("ETag", formatPostETag(restored.Version))
		h.recordAudit(u, k, postType, id, "restore_revision", map[string]any{"revision_id": revID, "version": restored.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":                 restored,
		"restored_revision_id": revID,
	})
}

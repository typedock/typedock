package api

import (
	"encoding/json"
	"errors"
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
		h.handleContentRevisionsList(w, r, u, k, "post")
	}))
	mux.HandleFunc("POST /api/v1/posts/{id}/revisions/{rev}/restore", h.withAPIKey("", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentRevisionRestore(w, r, u, k, "post")
	}))

	mux.HandleFunc("GET /api/v1/pages/{id}/revisions", h.withAPIKey("pages:read", func(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
		h.handleContentRevisionsList(w, r, u, k, "page")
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
	writeJSON(w, http.StatusOK, map[string]any{"data": toCategoryDTO(updated)})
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
	writeJSON(w, http.StatusOK, map[string]any{"data": toTagDTO(updated)})
}

func (h *Handler) handleContentRevisionsList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey, postType string) {
	id := r.PathValue("id")
	existing, err := h.Posts.GetByID(id)
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load "+postType, err)
		return
	}
	// Apply the same visibility rule as content GET (published non-gated, own author, or edit_any)
	// and return 404 (not 403) when not visible to avoid ID enumeration.
	if existing == nil || existing.PostType != postType || !canReadPost(u, k, postType, existing) {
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
	// Defense-in-depth: never leak historical revisions containing a reader_gate block
	// to callers who lack edit authority over the content.
	canInspectGated := (existing.AuthorID != "" && u != nil && existing.AuthorID == u.ID) || canEditWithKey(u, k, postType, existing.AuthorID)
	var filtered []*content.PostRevision
	var total int
	var hasMore bool
	if canInspectGated {
		var cErr error
		total, cErr = h.Posts.CountRevisions(id)
		if cErr != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to count revisions", cErr)
			return
		}
		revs, err := h.Posts.ListRevisions(id, limit+1)
		if err != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to list revisions", err)
			return
		}
		if len(revs) > limit {
			hasMore = true
			revs = revs[:limit]
		}
		filtered = revs
	} else {
		allRevs, err := h.Posts.ListRevisions(id, 500)
		if err != nil {
			h.writeInternalError(w, http.StatusInternalServerError, "failed to list revisions", err)
			return
		}
		filtered = make([]*content.PostRevision, 0, len(allRevs))
		for _, rev := range allRevs {
			if content.HasReaderGate(rev.Body) {
				continue
			}
			filtered = append(filtered, rev)
		}
		total = len(filtered)
		if len(filtered) > limit {
			hasMore = true
			filtered = filtered[:limit]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": toRevisionDTOs(filtered),
		"meta": map[string]any{"total": total, "page": 1, "limit": limit, "has_more": hasMore},
	})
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
	if !canEditWithKey(u, k, postType, existing.AuthorID) {
		reqScope := postType + "s:edit_any"
		if existing.AuthorID != "" && existing.AuthorID == u.ID {
			reqScope = postType + "s:edit_own"
		}
		writeForbiddenScope(w, "cannot edit this "+postType, reqScope)
		return
	}
	if !auth.CanModifyPublishedContent(u, k, postType, existing.Status, existing.Status) {
		writeForbiddenScope(w, "cannot restore revision on live "+postType, postType+"s:publish")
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

	restored, err := h.Posts.RestoreRevisionExpectedVersionContext(content.WithPostEventSource(r.Context(), content.PostSourceAPI), id, revID, u.ID, existing.Version, func(rawBody string) string {
		return h.filterBodyForUser(u, k, rawBody)
	})
	var partial *content.PartialPostSaveError
	if err != nil && !errors.As(err, &partial) {
		if errors.Is(err, content.ErrVersionConflict) {
			writeJSONError(w, http.StatusConflict, "content was modified concurrently; please retry")
			return
		}
		h.writeInternalError(w, http.StatusBadRequest, "failed to restore revision", err)
		return
	}
	if restored != nil {
		w.Header().Set("ETag", formatPostETag(restored.Version))
		h.recordAudit(u, k, postType, id, "restore_revision", map[string]any{"revision_id": revID, "version": restored.Version})
	}
	result := map[string]any{"data": toPostDTO(restored), "restored_revision_id": revID}
	if partial != nil {
		result["saved_id"] = partial.PostID
		result["warnings"] = []string{core.PublicError(h.Config, "revision restored with a partial save or reload warning", partial)}
	}
	writeJSON(w, http.StatusOK, result)
}

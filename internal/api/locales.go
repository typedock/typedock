package api

import (
	"errors"
	"net/http"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
)

func (h *Handler) resolveContentLocale(w http.ResponseWriter, requested string) (string, bool) {
	locale, err := h.Site.ResolveContentLocale(requested)
	if errors.Is(err, content.ErrInvalidContentLocale) {
		writeJSON(w, http.StatusUnprocessableEntity, APIError{
			Error: "Invalid or inactive content language", Code: "content.invalid_locale", Field: "locale",
		})
		return "", false
	}
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to resolve content language", err)
		return "", false
	}
	return locale, true
}

func (h *Handler) writeContentLocaleError(w http.ResponseWriter, u *auth.User, k *auth.APIKey, err error) bool {
	if errors.Is(err, content.ErrInvalidContentLocale) {
		writeJSON(w, http.StatusUnprocessableEntity, APIError{
			Error: "Invalid or inactive content language", Code: "content.invalid_locale", Field: "locale",
		})
		return true
	}
	var conflict *content.TranslationConflict
	if !errors.As(err, &conflict) {
		return false
	}
	response := APIError{Error: "Content conflicts with an existing resource", Code: "content." + conflict.Code, Field: conflict.Field}
	if conflict.ExistingID != "" {
		if existing, err := h.Posts.GetByID(conflict.ExistingID); err == nil && existing != nil {
			scope := existing.PostType + "s:read"
			if auth.Can(u, scope) && k.Allows(scope) && canReadPost(u, k, existing.PostType, existing) {
				response.ExistingID = existing.ID
			}
		}
	}
	writeJSON(w, http.StatusConflict, response)
	return true
}

func (h *Handler) validatePostTranslation(w http.ResponseWriter, u *auth.User, k *auth.APIKey, existing *content.Post, in content.PostInput) bool {
	err := h.Posts.ValidatePostTranslation(existing, in)
	if err == nil {
		return true
	}
	if !h.writeContentLocaleError(w, u, k, err) {
		h.writeInternalError(w, http.StatusBadRequest, "failed to validate content path or translation group", err)
	}
	return false
}

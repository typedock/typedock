package admin

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/reader"
)

func (h *Handler) registerReaderScopeRoutes(mux *http.ServeMux, requirePerm func(string, http.HandlerFunc) http.Handler) {
	mux.Handle("GET /admin/reader-scopes", requirePerm("categories:manage", h.handleReaderScopesIndex))
	mux.Handle("POST /admin/reader-scopes", requirePerm("categories:manage", h.handleReaderScopeCreate))
	mux.Handle("POST /admin/reader-scopes/{id}", requirePerm("categories:manage", h.handleReaderScopeUpdate))
	mux.Handle("POST /admin/reader-scopes/{id}/delete", requirePerm("categories:manage", h.handleReaderScopeDelete))
}

func (h *Handler) handleReaderScopesIndex(w http.ResponseWriter, r *http.Request) {
	var scopes []*reader.Scope
	var editScope *reader.Scope
	if h.Reader != nil && h.Reader.Scopes != nil {
		list, err := h.Reader.Scopes.List()
		if err != nil {
			slog.Warn("admin: failed to list reader scopes", "err", err)
		} else {
			scopes = list
		}
		if editID := strings.TrimSpace(r.URL.Query().Get("edit")); editID != "" {
			if sc, err := h.Reader.Scopes.GetByID(editID); err == nil && sc != nil {
				editScope = sc
			}
		}
	}

	ttlDays := 30
	if editScope != nil && editScope.TTLSeconds > 0 {
		days := editScope.TTLSeconds / 86400
		if days < 1 {
			days = 1
		}
		ttlDays = days
	}

	h.render(w, r, "reader_scopes_index.html", "reader-scopes", map[string]any{
		"scopes":        scopes,
		"edit_scope":    editScope,
		"edit_ttl_days": ttlDays,
	})
}

func parseReaderScopeInput(r *http.Request) reader.ScopeInput {
	ttlSeconds := 0
	if rawSec := strings.TrimSpace(r.FormValue("ttl_seconds")); rawSec != "" {
		if n, err := strconv.Atoi(rawSec); err == nil && n > 0 {
			ttlSeconds = n
		}
	} else if rawDays := strings.TrimSpace(r.FormValue("ttl_days")); rawDays != "" {
		if d, err := strconv.Atoi(rawDays); err == nil && d > 0 {
			ttlSeconds = d * 86400
		}
	}
	return reader.ScopeInput{
		Name:          strings.TrimSpace(r.FormValue("name")),
		Scope:         strings.TrimSpace(r.FormValue("scope")),
		UnlockType:    strings.TrimSpace(r.FormValue("unlock_type")),
		Passcode:      r.FormValue("passcode"),
		ClearPasscode: r.FormValue("clear_passcode") == "1" || r.FormValue("clear_passcode") == "true" || r.FormValue("clear_passcode") == "on",
		FormSlug:      strings.TrimSpace(r.FormValue("form_slug")),
		CTALabel:      strings.TrimSpace(r.FormValue("cta_label")),
		CTAURL:        strings.TrimSpace(r.FormValue("cta_url")),
		TTLSeconds:    ttlSeconds,
	}
}

func (h *Handler) handleReaderScopeCreate(w http.ResponseWriter, r *http.Request) {
	if h.Reader == nil || h.Reader.Scopes == nil {
		setFlash(w, r, "error", "Reader gate service is not available.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes"), http.StatusFound)
		return
	}
	in := parseReaderScopeInput(r)
	if _, err := h.Reader.Scopes.Create(in); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "Reader scope created.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes"), http.StatusFound)
}

func (h *Handler) handleReaderScopeUpdate(w http.ResponseWriter, r *http.Request) {
	if h.Reader == nil || h.Reader.Scopes == nil {
		setFlash(w, r, "error", "Reader gate service is not available.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes"), http.StatusFound)
		return
	}
	id := r.PathValue("id")
	in := parseReaderScopeInput(r)
	if strings.TrimSpace(r.FormValue("ttl_seconds")) == "" {
		if existing, gerr := h.Reader.Scopes.GetByID(id); gerr == nil && existing != nil && existing.TTLSeconds > 0 {
			displayedDays := existing.TTLSeconds / 86400
			if displayedDays < 1 {
				displayedDays = 1
			}
			if in.TTLSeconds == displayedDays*86400 {
				in.TTLSeconds = existing.TTLSeconds
			}
		}
	}
	if _, err := h.Reader.Scopes.Update(id, in); err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes?edit="+id), http.StatusFound)
		return
	}
	setFlash(w, r, "success", "Reader scope updated.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes"), http.StatusFound)
}

func (h *Handler) handleReaderScopeDelete(w http.ResponseWriter, r *http.Request) {
	if h.Reader == nil || h.Reader.Scopes == nil {
		setFlash(w, r, "error", "Reader gate service is not available.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes"), http.StatusFound)
		return
	}
	id := r.PathValue("id")
	if err := h.Reader.Scopes.Delete(id); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", "Reader scope deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/reader-scopes"), http.StatusFound)
}

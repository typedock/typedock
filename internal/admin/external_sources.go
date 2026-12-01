package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/external"
)

func (h *Handler) registerExternalSourceRoutes(
	mux *http.ServeMux,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/external-sources", requirePerm("external_sources:manage", h.handleExternalSourcesIndex))
	mux.Handle("POST /admin/external-sources", requirePerm("external_sources:manage", h.handleExternalSourceCreate))
	mux.Handle("POST /admin/external-sources/{id}/test", requirePerm("external_sources:manage", h.handleExternalSourceTest))
	mux.Handle("POST /admin/external-sources/{id}/toggle-pages", requirePerm("external_sources:manage", h.handleExternalSourceTogglePages))
	mux.Handle("POST /admin/external-sources/{id}/clear-cache", requirePerm("external_sources:manage", h.handleExternalSourceClearCache))
	mux.Handle("POST /admin/external-sources/{id}/delete", requirePerm("external_sources:manage", h.handleExternalSourceDelete))
}

func (h *Handler) handleExternalSourcesIndex(w http.ResponseWriter, r *http.Request) {
	var sources []*external.Source
	if h.External != nil {
		sources, _ = h.External.List()
	}
	h.render(w, r, "external_sources_index.html", "external-sources", map[string]any{
		"sources":   sources,
		"providers": external.SupportedProviders(),
	})
}

func (h *Handler) handleExternalSourceCreate(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		setFlash(w, r, "error", "External source service is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}

	provider := strings.TrimSpace(r.FormValue("provider"))
	cfgMap := map[string]string{}
	if raw := strings.TrimSpace(r.FormValue("config_json")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfgMap); err != nil {
			setFlash(w, r, "error", fmt.Sprintf("Invalid config JSON: %v", err))
			http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
			return
		}
	}
	// Convenience form inputs override/populate common keys
	if ep := strings.TrimSpace(r.FormValue("endpoint_url")); ep != "" {
		switch provider {
		case "wordpress_rest":
			cfgMap["base_url"] = ep
		case "github_issues", "github_docs":
			cfgMap["repo"] = ep
		default:
			cfgMap["url"] = ep
		}
	}

	mapFields := map[string]string{}
	if raw := strings.TrimSpace(r.FormValue("mapping_json")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &mapFields); err != nil {
			setFlash(w, r, "error", fmt.Sprintf("Invalid field mapping JSON: %v", err))
			http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
			return
		}
	}

	creds := map[string]string{}
	if tok := strings.TrimSpace(r.FormValue("credential_token")); tok != "" {
		creds["token"] = tok
		creds["api_key"] = tok
	}

	ttl, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("cache_ttl_seconds")))
	if ttl <= 0 {
		ttl = 600
	}

	var exposePages *bool
	switch strings.ToLower(strings.TrimSpace(r.FormValue("expose_pages"))) {
	case "1", "true", "yes":
		v := true
		exposePages = &v
	case "0", "false", "no":
		v := false
		exposePages = &v
	}

	src, err := h.External.Create(external.SourceInput{
		Name:            strings.TrimSpace(r.FormValue("name")),
		Slug:            strings.TrimSpace(r.FormValue("slug")),
		Description:     strings.TrimSpace(r.FormValue("description")),
		Provider:        provider,
		Status:          "active",
		Config:          cfgMap,
		FieldMapping:    mapFields,
		Credentials:     creds,
		CacheTTLSeconds: ttl,
		ExposePages:     exposePages,
	})
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Failed to create external source: %v", err))
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}

	if src.ExposePages {
		setFlash(w, r, "success", fmt.Sprintf("External source %q created (/sources/%s).", src.Name, src.Slug))
	} else {
		setFlash(w, r, "success", fmt.Sprintf("External source %q created (component-only, slug: %s).", src.Name, src.Slug))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	count, err := h.External.TestSource(id)
	if err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Connection test failed: %v", err))
	} else {
		setFlash(w, r, "success", fmt.Sprintf("Connection succeeded! Fetched %d item(s).", count))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceTogglePages(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	id := r.PathValue("id")
	src, err := h.External.GetByID(id)
	if err != nil || src == nil {
		setFlash(w, r, "error", "External source not found.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
		return
	}
	next := !src.ExposePages
	if err := h.External.SetExposePages(id, next); err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Update failed: %v", err))
	} else if next {
		setFlash(w, r, "success", fmt.Sprintf("Public pages enabled for %q (/sources/%s).", src.Name, src.Slug))
	} else {
		setFlash(w, r, "success", fmt.Sprintf("Public pages disabled for %q (component-only, external links by default).", src.Name))
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceClearCache(w http.ResponseWriter, r *http.Request) {
	if h.External != nil {
		if id := r.PathValue("id"); id != "" {
			if src, err := h.External.GetByID(id); err == nil && src != nil {
				h.External.ClearSourceCache(src.Slug)
			} else {
				h.External.ClearCache()
			}
		} else {
			h.External.ClearCache()
		}
	}
	setFlash(w, r, "success", "External source cache cleared.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

func (h *Handler) handleExternalSourceDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.External.Delete(id); err != nil {
		setFlash(w, r, "error", fmt.Sprintf("Delete failed: %v", err))
	} else {
		setFlash(w, r, "success", "External source deleted.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/external-sources"), http.StatusFound)
}

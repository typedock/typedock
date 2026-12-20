package admin

import (
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

func (h *Handler) registerSEORoutes(
	mux *http.ServeMux,
	requirePerm func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/settings/seo", requirePerm("settings:manage", h.handleSettingsSEOGet))
	mux.Handle("POST /admin/settings/seo", requirePerm("settings:manage", h.handleSettingsSEOPost))
}

func (h *Handler) handleSettingsSEOGet(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "settings_seo.html", "seo", map[string]any{
		"seo_default_robots":             h.Site.GetString("seo.default_robots", "index, follow"),
		"seo_default_og":                 h.Site.GetString("seo.default_og_image", ""),
		"seo_twitter_handle":             h.Site.GetString("seo.twitter_handle", ""),
		"seo_disallow_all":               h.Site.GetString("seo.robots_disallow_all", "0") == "1",
		"seo_robots_txt":                 h.Site.GetString("seo.robots_txt", ""),
		"seo_llms_txt":                   h.Site.GetString("seo.llms_txt", ""),
		"search_public_api_cross_origin": h.Site.GetBool("search.public_api_allow_cross_origin", false),
	})
}

func (h *Handler) handleSettingsSEOPost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		setFlash(w, r, "error", "Failed to parse SEO settings: "+err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/seo"), http.StatusFound)
		return
	}
	disallow := "0"
	if r.FormValue("robots_disallow_all") == "1" {
		disallow = "1"
	}
	opts := []content.Option{
		{Key: "seo.default_robots", Value: strings.TrimSpace(r.FormValue("default_robots"))},
		{Key: "seo.default_og_image", Value: strings.TrimSpace(r.FormValue("default_og_image"))},
		{Key: "seo.twitter_handle", Value: strings.TrimSpace(r.FormValue("twitter_handle"))},
		{Key: "seo.robots_disallow_all", Value: disallow},
		{Key: "seo.robots_txt", Value: strings.TrimSpace(r.FormValue("robots_txt"))},
	}
	if r.Form.Has("llms_txt") {
		opts = append(opts, content.Option{Key: "seo.llms_txt", Value: strings.TrimSpace(r.FormValue("llms_txt"))})
	}
	if r.Form.Has("search_public_api_allow_cross_origin_present") {
		allow := "0"
		if r.FormValue("search_public_api_allow_cross_origin") == "1" {
			allow = "1"
		}
		opts = append(opts, content.Option{Key: "search.public_api_allow_cross_origin", Value: allow})
	}
	err := h.Site.SetMany("seo", opts)
	if err != nil {
		setFlash(w, r, "error", "Failed to save SEO settings: "+err.Error())
	} else {
		setFlash(w, r, "success", "SEO settings saved.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/seo"), http.StatusFound)
}

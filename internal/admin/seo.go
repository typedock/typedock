package admin

import (
	"net/http"
	"strings"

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
		"seo_default_robots":  h.Site.GetString("seo.default_robots", "index, follow"),
		"seo_default_og":      h.Site.GetString("seo.default_og_image", ""),
		"seo_twitter_handle":  h.Site.GetString("seo.twitter_handle", ""),
		"seo_disallow_all":    h.Site.GetString("seo.robots_disallow_all", "0") == "1",
		"seo_robots_txt":      h.Site.GetString("seo.robots_txt", ""),
	})
}

func (h *Handler) handleSettingsSEOPost(w http.ResponseWriter, r *http.Request) {
	_ = h.Site.Set("seo.default_robots", strings.TrimSpace(r.FormValue("default_robots")), "seo")
	_ = h.Site.Set("seo.default_og_image", strings.TrimSpace(r.FormValue("default_og_image")), "seo")
	_ = h.Site.Set("seo.twitter_handle", strings.TrimSpace(r.FormValue("twitter_handle")), "seo")
	disallow := "0"
	if r.FormValue("robots_disallow_all") == "1" {
		disallow = "1"
	}
	_ = h.Site.Set("seo.robots_disallow_all", disallow, "seo")
	_ = h.Site.Set("seo.robots_txt", strings.TrimSpace(r.FormValue("robots_txt")), "seo")

	setFlash(w, r, "success", "SEO settings saved.")
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/seo"), http.StatusFound)
}

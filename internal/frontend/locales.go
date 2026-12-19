package frontend

import (
	"net/http"
	"path"
	"strings"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
)

// LocaleMiddleware runs after application base-path resolution and before public routing.
func (h *Handler) LocaleMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if content.SharedPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		def := h.Site.Info().Language
		segment, rest, hasSlash := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		locale := def
		if segment != def && content.ValidPublicLocale(segment) &&
			(r.URL.RawPath == "" || strings.HasPrefix(r.URL.RawPath, "/"+segment+"/") || r.URL.RawPath == "/"+segment) {
			locales, err := h.Site.PublicLocales()
			if err != nil {
				http.Error(w, core.PublicError(h.Config, "Failed to load public languages", err), http.StatusInternalServerError)
				return
			}
			for _, loc := range locales {
				if loc.Code != segment {
					continue
				}
				locale = segment
				route := "/" + rest
				cleaned := path.Clean(route)
				if (route != "/" && cleaned != strings.TrimSuffix(route, "/")) || content.SharedPublicPath(cleaned) {
					http.NotFound(w, r)
					return
				}
				if !hasSlash {
					target := core.URL(r.Context(), "/"+segment+"/")
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusPermanentRedirect)
					return
				}
				r = r.Clone(r.Context())
				r.URL.Path = route
				if r.URL.RawPath != "" {
					r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, "/"+segment)
				}
				break
			}
		}
		next.ServeHTTP(w, r.WithContext(i18n.WithLocale(r.Context(), locale)))
	})
}

func (h *Handler) publicURL(r *http.Request, path string) string {
	return core.URL(r.Context(), content.LocalizedPath(path, i18n.Locale(r.Context()), h.Site.Info().Language))
}

// readerRequest carries the canonical public path when reader-gate code builds a return URL.
func (h *Handler) readerRequest(r *http.Request) *http.Request {
	locale, def := i18n.Locale(r.Context()), h.Site.Info().Language
	if locale == "" || locale == def {
		return r
	}
	req := r.Clone(r.Context())
	req.URL.Path = content.LocalizedPath(r.URL.Path, locale, def)
	if r.URL.RawPath != "" {
		req.URL.RawPath = content.LocalizedPath(r.URL.RawPath, locale, def)
	}
	return req
}

func (h *Handler) localeLinks(rc *component.RenderContext) []component.LocaleLink {
	langs, err := h.Site.PublicLocales()
	if err != nil || len(langs) < 2 {
		return nil
	}
	group, isHome := "", false
	if rc.Post != nil {
		group = rc.Post.TranslationGroupID
		isHome = rc.Post.PostType == "page" && rc.HomePageID == rc.Post.ID && rc.HomeMode == "page"
	}
	posts := h.publicTranslations(group)
	return linksForLocales(rc, langs, posts, isHome, true)
}

func (h *Handler) publicTranslations(group string) map[string]*content.Post {
	if group == "" {
		return nil
	}
	posts, err := h.Posts.ListAll(content.PostFilter{TranslationGroupID: group, Status: "published"})
	if err != nil {
		return nil
	}
	byLocale := make(map[string]*content.Post, len(posts))
	for _, post := range posts {
		byLocale[post.Locale] = post
	}
	return byLocale
}

func linksForLocales(rc *component.RenderContext, langs []content.PublicLocale, posts map[string]*content.Post, isHome, withFallback bool) []component.LocaleLink {
	var links []component.LocaleLink
	for _, lang := range langs {
		post := posts[lang.Code]
		if post == nil && !withFallback {
			continue
		}
		path := "/"
		if post != nil && !isHome {
			path = rc.PostPath(post)
		}
		links = append(links, component.LocaleLink{
			Code: lang.Code, Name: lang.Name, URL: rc.URLForLocale(lang.Code, path), IsCurrent: lang.Code == rc.Locale,
			HasTranslation: post != nil,
			Indexable:      post != nil && !strings.Contains(strings.ToLower(post.Robots), "noindex"),
		})
	}
	return links
}

func (h *Handler) renderMissingTranslation(w http.ResponseWriter, r *http.Request, group string, isHome bool) {
	rc := h.newRenderContext(r, "404", nil, nil)
	langs, err := h.Site.PublicLocales()
	if err != nil {
		h.render404(w, r)
		return
	}
	links := linksForLocales(rc, langs, h.publicTranslations(group), isHome, false)
	h.renderLayout(w, r, "404.html", map[string]any{
		"body_class": "error-404", "available_translations": links,
	}, rc, http.StatusNotFound)
}

// renderMissingPath only suggests translations when exactly one public group owns the path.
func (h *Handler) renderMissingPath(w http.ResponseWriter, r *http.Request, slug, postType string) {
	langs, err := h.Site.PublicLocales()
	if err != nil || len(langs) < 2 {
		h.render404(w, r)
		return
	}
	info := h.Site.Info()
	active := make(map[string]bool, len(langs))
	for _, lang := range langs {
		active[lang.Code] = true
	}
	group := ""
	posts, err := h.Posts.ListAll(content.PostFilter{Slug: slug, PostType: postType, Status: "published"})
	if err != nil {
		h.render404(w, r)
		return
	}
	for _, post := range posts {
		if !active[post.Locale] || content.PostPublicPath(post, info) != strings.TrimRight(r.URL.EscapedPath(), "/") {
			continue
		}
		if group != "" && group != post.TranslationGroupID {
			h.render404(w, r)
			return
		}
		group = post.TranslationGroupID
	}
	if group == "" {
		h.render404(w, r)
		return
	}
	h.renderMissingTranslation(w, r, group, false)
}

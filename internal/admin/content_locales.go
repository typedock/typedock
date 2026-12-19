package admin

import (
	"net/http"
	"net/url"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

type editorLocaleLink struct {
	Name    string
	URL     string
	Current bool
}

func (h *Handler) handleNewPostInLocale(w http.ResponseWriter, r *http.Request, postType string) {
	locale, err := h.Site.ResolveContentLocale(r.URL.Query().Get("locale"))
	if err != nil {
		http.Error(w, core.PublicError(h.Config, "Invalid content language", err), http.StatusBadRequest)
		return
	}
	post := &content.Post{PostType: postType, Status: "draft", Locale: locale}
	missingParent := false
	parentTranslationURL := ""
	if sourceID := r.URL.Query().Get("translate_from"); sourceID != "" {
		source, err := h.Posts.GetByID(sourceID)
		if err != nil {
			http.Error(w, core.PublicError(h.Config, "Failed to load source article", err), http.StatusInternalServerError)
			return
		}
		if source == nil || source.PostType != postType || source.Locale == locale ||
			!auth.CanEditContent(auth.CurrentUser(r.Context()), postType, source.AuthorID) {
			http.NotFound(w, r)
			return
		}
		post.TranslationGroupID = source.TranslationGroupID
		if source.ParentID != "" {
			parent, err := h.Posts.GetByID(source.ParentID)
			if err != nil {
				http.Error(w, core.PublicError(h.Config, "Failed to load source parent", err), http.StatusInternalServerError)
				return
			}
			if parent != nil {
				parts, err := h.Posts.ListAll(content.PostFilter{PostType: "page", Locale: locale, TranslationGroupID: parent.TranslationGroupID})
				if err != nil {
					http.Error(w, core.PublicError(h.Config, "Failed to load parent translation", err), http.StatusInternalServerError)
					return
				}
				if len(parts) != 0 {
					post.ParentID = parts[0].ID
				} else {
					missingParent = true
					user := auth.CurrentUser(r.Context())
					if auth.Can(user, "pages:create") && auth.CanEditContent(user, "page", parent.AuthorID) {
						query := url.Values{"locale": {locale}, "translate_from": {parent.ID}}
						parentTranslationURL = core.URL(r.Context(), "/admin/pages/new?"+query.Encode())
					}
				}
			}
		}
	}
	h.renderPostEditorWithLocale(w, r, post, postType, missingParent, parentTranslationURL)
}

func (h *Handler) editorLanguageLinks(r *http.Request, post *content.Post, locale, postType string) []editorLocaleLink {
	locales, err := h.Site.PublicLocales()
	if err != nil || len(locales) < 2 {
		return nil
	}
	newPath := "/admin/posts/new"
	if postType == "page" {
		newPath = "/admin/pages/new"
	}
	var group []*content.Post
	if post.TranslationGroupID != "" {
		group, err = h.Posts.ListAll(content.PostFilter{TranslationGroupID: post.TranslationGroupID, Status: "all"})
		if err != nil {
			return nil
		}
	}
	posts := make(map[string]*content.Post, len(group))
	for _, existing := range group {
		posts[existing.Locale] = existing
	}
	source := post.ID
	if source == "" {
		source = r.URL.Query().Get("translate_from")
	}
	var links []editorLocaleLink
	user := auth.CurrentUser(r.Context())
	for _, loc := range locales {
		link := editorLocaleLink{Name: loc.Name, Current: loc.Code == locale}
		if existing := posts[loc.Code]; existing != nil {
			if auth.CanEditContent(user, postType, existing.AuthorID) {
				link.URL = core.URL(r.Context(), "/admin/posts/"+existing.ID+"/edit")
			}
		} else if auth.Can(user, postType+"s:create") {
			params := url.Values{"locale": {loc.Code}}
			if source != "" {
				params.Set("translate_from", source)
			}
			link.URL = core.URL(r.Context(), newPath+"?"+params.Encode())
		}
		links = append(links, link)
	}
	return links
}

func (h *Handler) contentLocaleOptions() []content.PublicLocale {
	langs, err := h.Site.PublicLocales()
	if err != nil || len(langs) < 2 {
		return nil
	}
	return langs
}

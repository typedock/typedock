package frontend

import (
	"fmt"
	"net/http"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/external"
)

func (h *Handler) handleExternalSourceList(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		h.render404(w, r)
		return
	}
	slug := r.PathValue("slug")
	srcMeta, err := h.External.GetBySlug(slug)
	if err != nil || srcMeta == nil || srcMeta.Status != "active" || !srcMeta.ExposePages {
		h.render404(w, r)
		return
	}

	src, items, err := h.External.FetchList(slug, 50)
	if err != nil {
		http.Error(w, fmt.Sprintf("External source error: %v", err), http.StatusBadGateway)
		return
	}
	if src == nil || src.Status != "active" || !src.ExposePages {
		h.render404(w, r)
		return
	}

	rc := h.newRenderContext(r, "archive", nil, nil)
	postViews := make([]map[string]any, 0, len(items))
	for _, it := range items {
		shortDate := it.PublishedAt
		if len(shortDate) >= 10 {
			shortDate = shortDate[:10]
		}
		postViews = append(postViews, map[string]any{
			"id":           it.ID,
			"title":        it.Title,
			"slug":         it.Slug,
			"excerpt":      it.Excerpt,
			"published_at": it.PublishedAt,
			"date":         shortDate,
			"author_name":  it.Author,
			"thumbnail":    it.ImageURL,
			"url":          rc.URL("/sources/" + content.EncodeSlugPath(src.Slug) + "/" + content.EncodeSlugPath(it.Slug)),
			"external_url": it.URL,
		})
	}

	layout := "archive.html"
	if h.Engine.HasLayout("source-list.html") {
		layout = "source-list.html"
	}

	h.renderLayout(w, r, layout, map[string]any{
		"body_class":          "archive external-source external-source-" + src.Slug,
		"archive_title":       src.Name,
		"archive_description": src.Description,
		"source":              src,
		"items":               items,
		"posts":               postViews,
		"breadcrumbs": []map[string]any{
			{"label": "Home", "url": rc.URL("/")},
			{"label": src.Name, "url": ""},
		},
		"pagination": buildPaginationQuery(1, max(len(items), 1), len(items), rc.URL("/sources/"+content.EncodeSlugPath(src.Slug))),
	}, rc, http.StatusOK)
}

func (h *Handler) handleExternalSourceDetail(w http.ResponseWriter, r *http.Request) {
	if h.External == nil {
		h.render404(w, r)
		return
	}
	slug := r.PathValue("slug")
	srcMeta, err := h.External.GetBySlug(slug)
	if err != nil || srcMeta == nil || srcMeta.Status != "active" || !srcMeta.ExposePages {
		h.render404(w, r)
		return
	}

	itemSlug := r.PathValue("item")
	src, item, err := h.External.FetchDetail(slug, itemSlug)
	if err != nil {
		http.Error(w, fmt.Sprintf("External source error: %v", err), http.StatusBadGateway)
		return
	}
	if src == nil || src.Status != "active" || !src.ExposePages || item == nil {
		h.render404(w, r)
		return
	}

	rc := h.newRenderContext(r, "page", nil, nil)
	shortDate := item.PublishedAt
	if len(shortDate) >= 10 {
		shortDate = shortDate[:10]
	}

	itemView := map[string]any{
		"id":            item.ID,
		"title":         item.Title,
		"slug":          item.Slug,
		"excerpt":       item.Excerpt,
		"rendered_body": item.BodyHTML,
		"published_at":  item.PublishedAt,
		"date":          shortDate,
		"author_name":   item.Author,
		"thumbnail":     item.ImageURL,
		"url":           rc.URL("/sources/" + content.EncodeSlugPath(src.Slug) + "/" + content.EncodeSlugPath(item.Slug)),
		"external_url":  item.URL,
	}

	layout := "page.html"
	if src.DetailTemplate != "" && h.Engine.HasLayout(src.DetailTemplate) {
		layout = src.DetailTemplate
	} else if h.Engine.HasLayout("source-detail.html") {
		layout = "source-detail.html"
	}

	// Provide a synthetic Post on rc so SEO meta picks up item title/excerpt cleanly
	rc.Post = &content.Post{
		Title:       item.Title,
		Excerpt:     item.Excerpt,
		PublishedAt: item.PublishedAt,
		OGImageURL:  item.ImageURL,
		AuthorName:  item.Author,
	}

	h.renderLayout(w, r, layout, map[string]any{
		"body_class":          "page external-source-detail external-source-" + src.Slug,
		"archive_title":       item.Title,
		"archive_description": item.Excerpt,
		"source":              src,
		"item":                item,
		"page":                itemView,
		"post":                itemView,
		"breadcrumbs": []map[string]any{
			{"label": "Home", "url": rc.URL("/")},
			{"label": src.Name, "url": rc.URL("/sources/" + content.EncodeSlugPath(src.Slug))},
			{"label": item.Title, "url": ""},
		},
	}, rc, http.StatusOK)
}

var _ = (*external.Source)(nil)

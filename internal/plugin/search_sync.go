package plugin

import (
	"context"
	"log/slog"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/search"
)

type searchSyncEntry struct {
	version int
	status  string
	action  string
}

func (m *Manager) syncSearchIndex(ctx context.Context, event content.PostLifecycleEvent) {
	if m == nil || m.Posts == nil || event.ID == "" {
		return
	}
	if !m.HasCapability(search.SearchCapability) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	action := "delete"
	status := event.Status
	if event.Name == content.PostDeleted || status == "deleted" {
		status = "deleted"
	} else if status == "published" {
		action = "upsert"
	}
	if action == "delete" && event.Name != content.PostDeleted && status != "deleted" && event.PreviousStatus != "published" {
		return
	}
	if m.searchAlreadySynced(event.ID, event.Version, status, action) {
		return
	}

	if action == "upsert" {
		post, err := m.Posts.GetByID(event.ID)
		if err != nil {
			slog.Warn("search index sync: failed to load post", "post_id", event.ID, "err", err)
			return
		}
		if post == nil || post.Status != "published" {
			action = "delete"
		} else {
			parentSlug := ""
			if post.ParentID != "" {
				if parent, perr := m.Posts.GetByID(post.ParentID); perr == nil && parent != nil {
					parentSlug = parent.Slug
				}
			}
			info := content.SiteInfo{Language: "en", PostsArchiveSlug: "posts"}
			if m.Site != nil {
				info = m.Site.Info()
			}
			basePath := ""
			if m.Config != nil {
				basePath = m.Config.AppBasePath
			}
			doc := search.PostDocument(post, info, basePath, parentSlug)
			payload := map[string]any{
				"action":    "upsert",
				"documents": []any{documentToMap(doc)},
			}
			res, err := m.callCapabilityContext(ctx, "", search.SearchCapability, payload)
			if err != nil {
				slog.Warn("search index upsert failed", "post_id", event.ID, "err", err)
				return
			}
			if errMsg := extractListenerError(res); errMsg != "" {
				slog.Warn("search index upsert rejected", "post_id", event.ID, "err", errMsg)
				return
			}
			m.rememberSearchSync(event.ID, event.Version, status, action)
			return
		}
	}

	payload := map[string]any{
		"action": "delete",
		"ids":    []string{event.ID},
	}
	res, err := m.callCapabilityContext(ctx, "", search.SearchCapability, payload)
	if err != nil {
		slog.Warn("search index delete failed", "post_id", event.ID, "err", err)
		return
	}
	if errMsg := extractListenerError(res); errMsg != "" {
		slog.Warn("search index delete rejected", "post_id", event.ID, "err", errMsg)
		return
	}
	if status == "deleted" {
		m.forgetSearchSync(event.ID)
	} else {
		m.rememberSearchSync(event.ID, event.Version, status, action)
	}
}

func documentToMap(doc search.Document) map[string]any {
	categories := make([]any, 0, len(doc.Categories))
	for _, c := range doc.Categories {
		categories = append(categories, c)
	}
	tags := make([]any, 0, len(doc.Tags))
	for _, t := range doc.Tags {
		tags = append(tags, t)
	}
	return map[string]any{
		"id":           doc.ID,
		"type":         doc.Type,
		"slug":         doc.Slug,
		"url":          doc.URL,
		"locale":       doc.Locale,
		"title":        doc.Title,
		"excerpt":      doc.Excerpt,
		"public_text":  doc.PublicText,
		"categories":   categories,
		"tags":         tags,
		"parent_slug":  doc.ParentSlug,
		"published_at": doc.PublishedAt,
		"updated_at":   doc.UpdatedAt,
	}
}

func (m *Manager) searchAlreadySynced(id string, version int, status, action string) bool {
	m.searchSyncMu.Lock()
	defer m.searchSyncMu.Unlock()
	if m.searchSyncState == nil {
		return false
	}
	entry, ok := m.searchSyncState[id]
	return ok && entry.version == version && entry.status == status && entry.action == action
}

func (m *Manager) rememberSearchSync(id string, version int, status, action string) {
	m.searchSyncMu.Lock()
	defer m.searchSyncMu.Unlock()
	if m.searchSyncState == nil {
		m.searchSyncState = make(map[string]searchSyncEntry)
	}
	if len(m.searchSyncState) >= 8192 {
		m.searchSyncState = make(map[string]searchSyncEntry)
	}
	m.searchSyncState[id] = searchSyncEntry{version: version, status: status, action: action}
}

func (m *Manager) forgetSearchSync(id string) {
	m.searchSyncMu.Lock()
	defer m.searchSyncMu.Unlock()
	delete(m.searchSyncState, id)
}

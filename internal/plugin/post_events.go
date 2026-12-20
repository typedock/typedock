package plugin

import (
	"context"

	"github.com/typedock/typedock/internal/content"
)

// HandlePostLifecycle forwards committed content changes to plugin subscribers.
func (m *Manager) HandlePostLifecycle(ctx context.Context, event content.PostLifecycleEvent) {
	m.emitEventContext(ctx, "", event.Name, map[string]any{
		"id":                   event.ID,
		"post_type":            event.PostType,
		"slug":                 event.Slug,
		"locale":               event.Locale,
		"translation_group_id": event.TranslationGroupID,
		"status":               event.Status,
		"previous_status":      event.PreviousStatus,
		"updated_at":           event.UpdatedAt,
		"version":              event.Version,
		"source":               string(event.Source),
	})
	m.syncSearchIndex(ctx, event)
}

func hostPostEvent(name string) bool {
	switch name {
	case content.PostSaved, content.PostPublished, content.PostDeleted:
		return true
	default:
		return false
	}
}

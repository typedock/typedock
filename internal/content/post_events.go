package content

import (
	"context"
	"database/sql"
	"errors"

	"github.com/typedock/typedock/internal/core"
)

type PostEventSource string

const postWriteAttempts = 8

// ErrPostDeleteCleanup means the content was deleted and SEO cleanup failed.
var ErrPostDeleteCleanup = errors.New("content deleted, but SEO cleanup failed")

const (
	PostSourceAdmin     PostEventSource = "admin"
	PostSourceAPI       PostEventSource = "api"
	PostSourceScheduler PostEventSource = "scheduler"

	PostSaved     = "post.saved"
	PostPublished = "post.published"
	PostDeleted   = "post.deleted"
)

// PostLifecycleEvent describes a committed change to a single post or page.
type PostLifecycleEvent struct {
	Name, ID, PostType, Slug, Locale, TranslationGroupID string
	Status, PreviousStatus, UpdatedAt                    string
	Version                                              int
	Source                                               PostEventSource
}

type postEventSourceKey struct{}

// WithPostEventSource records the entry point responsible for a content write.
func WithPostEventSource(ctx context.Context, source PostEventSource) context.Context {
	return context.WithValue(ctx, postEventSourceKey{}, source)
}

func (s *PostService) tracksPostEvents(ctx context.Context) bool {
	return s.OnLifecycle != nil && ctx.Value(postEventSourceKey{}) != nil
}

func (s *PostService) emitPostChange(ctx context.Context, p *Post, status, updatedAt string) {
	if !s.tracksPostEvents(ctx) {
		return
	}
	source, _ := ctx.Value(postEventSourceKey{}).(PostEventSource)
	event := PostLifecycleEvent{
		Name: PostSaved, ID: p.ID, PostType: p.PostType, Slug: p.Slug,
		Locale: p.Locale, TranslationGroupID: p.TranslationGroupID,
		Status: status, PreviousStatus: p.Status, UpdatedAt: updatedAt,
		Version: p.Version + 1, Source: source,
	}
	if status == "deleted" {
		event.Name = PostDeleted
	}
	s.OnLifecycle(ctx, event)
	if status == "published" && p.Status != status {
		event.Name = PostPublished
		s.OnLifecycle(ctx, event)
	}
}

const postEventColumns = `id, post_type, slug, locale, translation_group_id, status, COALESCE(version, 1)`

type postEventScanner interface {
	Scan(...any) error
}

func scanPostEvent(scanner postEventScanner, p *Post) error {
	return scanner.Scan(&p.ID, &p.PostType, &p.Slug, &p.Locale, &p.TranslationGroupID, &p.Status, &p.Version)
}

func (s *PostService) postEventSnapshot(ctx context.Context, id string) (*Post, error) {
	var p Post
	err := scanPostEvent(s.db.QueryRowContext(ctx, `SELECT `+postEventColumns+` FROM posts WHERE id = ?`, id), &p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &p, err
}

func (s *PostService) execPostWrite(ctx context.Context, version int, query string, args ...any) error {
	if version > 0 {
		query += ` AND COALESCE(version, 1) = ?`
		args = append(args, version)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil || version == 0 {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrVersionConflict
	}
	return err
}

// applyPostAction takes a fresh snapshot for each attempt so the event describes
// the row that was actually changed, even when requests race.
func (s *PostService) applyPostAction(ctx context.Context, id, newStatus string, write func(string, int) error) error {
	for range postWriteAttempts {
		var p *Post
		if s.tracksPostEvents(ctx) {
			var err error
			p, err = s.postEventSnapshot(ctx, id)
			if err != nil || p == nil {
				return err
			}
		}
		version := 0
		if p != nil {
			version = p.Version
		}
		now := core.NowUTC()
		err := write(now, version)
		if errors.Is(err, ErrVersionConflict) {
			continue
		}
		if err == nil {
			s.notifyChange()
			if p != nil {
				s.emitPostChange(ctx, p, newStatus, now)
			}
		}
		return err
	}
	return ErrVersionConflict
}

const scheduledPostDue = `status = 'scheduled' AND scheduled_at IS NOT NULL AND scheduled_at != '' AND REPLACE(scheduled_at, 'T', ' ') <= ?`
const publishScheduledSQL = `UPDATE posts SET status = 'published',
	published_at = COALESCE(published_at, scheduled_at, ?), updated_at = ?,
	version = COALESCE(version, 1) + 1 WHERE ` + scheduledPostDue

func (s *PostService) publishScheduledWithEvents(ctx context.Context, now string) (int64, error) {
	const batchSize = 128
	var count int64
	var afterID string
	defer func() {
		if count > 0 {
			s.notifyChange()
		}
	}()
	for {
		batch, err := s.duePostBatch(ctx, now, afterID, batchSize)
		if err != nil {
			return count, err
		}
		for i := range batch {
			p := &batch[i]
			afterID = p.ID
			err := s.execPostWrite(ctx, p.Version, publishScheduledSQL+` AND id = ?`, now, now, now, p.ID)
			if errors.Is(err, ErrVersionConflict) {
				continue
			}
			if err != nil {
				return count, err
			}
			count++
			s.emitPostChange(ctx, p, "published", now)
		}
		if len(batch) < batchSize {
			return count, nil
		}
	}
}

func (s *PostService) duePostBatch(ctx context.Context, now, afterID string, limit int) (_ []Post, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+postEventColumns+` FROM posts WHERE `+scheduledPostDue+` AND id > ? ORDER BY id LIMIT ?`, now, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	batch := make([]Post, 0, limit)
	for rows.Next() {
		var p Post
		if err := scanPostEvent(rows, &p); err != nil {
			return nil, err
		}
		batch = append(batch, p)
	}
	return batch, rows.Err()
}

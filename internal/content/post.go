package content

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// Post represents a blog post or static page in TypeDock.
type Post struct {
	ID                 string
	Slug               string
	Title              string
	Body               string
	BodyMarkdown       string
	Excerpt            string
	PostType           string // "post" | "page"
	Status             string // "draft" | "published" | "scheduled" | "trash"
	AuthorID           string
	AuthorName         string
	AuthorSlug         string
	ParentID           string
	SortOrder          int
	Template           string
	Layout             string
	Locale             string
	TranslationGroupID string
	PublishedAt        string
	ScheduledAt        string
	CreatedAt          string
	UpdatedAt          string
	OGImageID          string
	OGImageURL         string
	SEOTitle           string
	MetaDescription    string
	CanonicalURL       string
	Robots             string
	HasReaderGate      bool
	PublicText         string
	Version            int
	Categories         []*Category
	Tags               []*Tag
}

type PostRevision struct {
	ID           string
	PostID       string
	Title        string
	Body         string
	BodyMarkdown string
	AuthorID     string
	CreatedAt    string
}

type ArchiveMonth struct {
	YearMonth string // YYYY-MM
	Year      string
	Month     string
	Count     int
}

type PostFilter struct {
	Slug               string
	Locale             string
	TranslationGroupID string
	PostType           string
	Status             string // "" means all non-trash; "all" means everything including trash
	AuthorID           string
	ParentID           string
	CategoryID         string
	TagID              string
	Query              string
	PublicSearch       bool     // When true, search gated posts only against public_text (never protected body)
	YearMonth          string   // YYYY-MM
	PageIDs            []string // Restrict results to these post/page IDs (used for page subtree filters)
	Sort               string   // "newest" (default order) or "oldest"; explicit sort switches pages to date ordering too
	OrderByID          bool     // Deterministic p.id ASC ordering (used by search export)
	Limit              int
	Offset             int
}

type PostInput struct {
	StrictSlug         bool // Return a conflict when an explicitly requested slug is in use.
	Title              string
	Slug               string
	Body               string
	BodyMarkdown       string
	Excerpt            string
	PostType           string
	Status             string
	AuthorID           string
	ParentID           string
	SortOrder          int
	Template           string
	Layout             string
	Locale             string
	TranslationGroupID string
	PublishedAt        string
	ScheduledAt        string
	CategoryIDs        []string
	TagIDs             []string
	OGImageID          string
	SEOTitle           string
	MetaDescription    string
	CanonicalURL       string
	Robots             string
	ExternalSource     string
	ExternalID         string
	ExternalURL        string
	SetExternalSource  bool // When true, replace external_source directly (allowing explicit clear)
	SetExternalID      bool // When true, replace external_id directly (allowing explicit clear)
	SetExternalURL     bool // When true, replace external_url directly (allowing explicit clear)
	SaveRevision       bool
	// ExpectedVersion enforces atomic optimistic locking in Update when > 0.
	// If the persisted version differs, Update returns ErrVersionConflict without modifying follow-up tables.
	ExpectedVersion int
}

// ErrVersionConflict indicates an optimistic-locking mismatch in PostService.Update.
var ErrVersionConflict = errors.New("post version conflict")

// DuplicateExternalRefError indicates that Create collided with an existing post/page
// sharing the same (external_source, external_id) unique key.
type DuplicateExternalRefError struct {
	Existing *Post
	Err      error
}

func (e *DuplicateExternalRefError) Error() string {
	return fmt.Sprintf("content with the same external reference already exists (ID: %s): %v", e.Existing.ID, e.Err)
}

func (e *DuplicateExternalRefError) Unwrap() error { return e.Err }

// PartialPostSaveError means the post itself was saved, but related writes or the
// final reload failed. Callers must retain PostID instead of retrying Create.
// The returned *Post may be nil if the reload failed.
type PartialPostSaveError struct {
	PostID string
	Err    error
}

func (e *PartialPostSaveError) Error() string {
	return fmt.Sprintf("Content saved (ID: %s), but some related data could not be saved or loaded: %v", e.PostID, e.Err)
}

func (e *PartialPostSaveError) Unwrap() error { return e.Err }

type PostService struct {
	db          *db.DB
	OnChange    func()
	OnLifecycle func(context.Context, PostLifecycleEvent)
	generation  atomic.Uint64
}

func (s *PostService) notifyChange() {
	if s != nil {
		s.generation.Add(1)
		if s.db != nil {
			s.db.BumpContentGen()
		}
		if s.OnChange != nil {
			s.OnChange()
		}
	}
}

// Generation returns a monotonic in-process counter bumped on content changes.
// Search result caches include it in cache keys for automatic invalidation.
func (s *PostService) Generation() uint64 {
	if s == nil {
		return 0
	}
	if s.db != nil {
		return s.db.ContentGen()
	}
	return s.generation.Load()
}

func NewPostService(database *db.DB) *PostService {
	return &PostService{db: database}
}

const postSelectSQL = `
	SELECT p.id, p.slug, p.title, p.body, p.body_markdown, p.excerpt,
	       p.post_type, p.status, p.author_id,
	       COALESCE(NULLIF(u.display_name, ''), u.name, '') AS author_name,
	       COALESCE(u.slug, '') AS author_slug,
	       p.parent_id, p.sort_order, p.template, p.layout, p.locale, p.translation_group_id,
	       p.published_at, p.scheduled_at, p.created_at, p.updated_at,
	       COALESCE(sm.og_image_id, '') AS og_image_id,
	       COALESCE(m.path, '') AS og_image_url,
	       COALESCE(sm.seo_title, '') AS seo_title,
	       COALESCE(sm.meta_description, '') AS meta_description,
	       COALESCE(sm.canonical_url, '') AS canonical_url,
	       COALESCE(sm.robots, '') AS robots,
	       COALESCE(p.has_reader_gate, 0) AS has_reader_gate,
	       COALESCE(p.public_text, '') AS public_text,
	       COALESCE(p.version, 1) AS version
	FROM posts p
	LEFT JOIN users u ON u.id = p.author_id
	LEFT JOIN seo_meta sm ON sm.target_type = p.post_type AND sm.target_id = p.id
	LEFT JOIN media m ON m.id = sm.og_image_id
`

func scanPost(scanner interface{ Scan(dest ...any) error }) (*Post, error) {
	var (
		p                                                            Post
		body, bodyMD, excerpt, authorID, parentID, tpl, layout       sql.NullString
		publishedAt, scheduledAt                                     sql.NullString
		ogImageID, ogImageURL, seoTitle, metaDesc, canonical, robots string
		authorName, authorSlug                                       string
		hasReaderGate                                                int
		publicText                                                   string
	)
	err := scanner.Scan(
		&p.ID, &p.Slug, &p.Title, &body, &bodyMD, &excerpt,
		&p.PostType, &p.Status, &authorID,
		&authorName, &authorSlug,
		&parentID, &p.SortOrder, &tpl, &layout, &p.Locale, &p.TranslationGroupID,
		&publishedAt, &scheduledAt, &p.CreatedAt, &p.UpdatedAt,
		&ogImageID, &ogImageURL, &seoTitle, &metaDesc, &canonical, &robots,
		&hasReaderGate, &publicText, &p.Version,
	)
	if err != nil {
		return nil, err
	}
	p.Body = body.String
	p.BodyMarkdown = bodyMD.String
	p.Excerpt = excerpt.String
	p.AuthorID = authorID.String
	p.AuthorName = authorName
	p.AuthorSlug = authorSlug
	p.ParentID = parentID.String
	p.Template = tpl.String
	p.Layout = layout.String
	p.PublishedAt = publishedAt.String
	p.ScheduledAt = scheduledAt.String
	p.OGImageID = ogImageID
	p.OGImageURL = normalizeMediaURL(ogImageURL)
	p.SEOTitle = seoTitle
	p.MetaDescription = metaDesc
	p.CanonicalURL = canonical
	p.Robots = robots
	p.HasReaderGate = hasReaderGate != 0 || HasReaderGate(p.Body)
	p.PublicText = publicText
	if p.HasReaderGate {
		p.PublicText = PlainTextFromPost(p.Body, p.BodyMarkdown)
	}
	return &p, nil
}

// RecomputeReaderGateMetadata refreshes has_reader_gate and public_text for posts
// that contain a reader_gate block or have has_reader_gate set.
func RecomputeReaderGateMetadata(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}) error {
	rows, err := q.QueryContext(ctx,
		`SELECT id, COALESCE(body, ''), COALESCE(body_markdown, ''), COALESCE(has_reader_gate, 0), COALESCE(public_text, '')
		 FROM posts
		 WHERE COALESCE(has_reader_gate, 0) != 0 OR COALESCE(body, '') LIKE '%reader_gate%'`)
	if err != nil {
		return err
	}
	type candidate struct {
		id         string
		hasGate    int
		publicText string
	}
	var updates []candidate
	for rows.Next() {
		var id, body, bodyMD, curPublic string
		var curGate int
		if err := rows.Scan(&id, &body, &bodyMD, &curGate, &curPublic); err != nil {
			return errors.Join(err, rows.Close())
		}
		wantGate := 0
		if HasReaderGate(body) {
			wantGate = 1
		}
		wantPublic := PlainTextFromPost(body, bodyMD)
		if curGate != wantGate || curPublic != wantPublic {
			updates = append(updates, candidate{id: id, hasGate: wantGate, publicText: wantPublic})
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := q.ExecContext(ctx,
			`UPDATE posts SET has_reader_gate = ?, public_text = ? WHERE id = ?`,
			u.hasGate, u.publicText, u.id,
		); err != nil {
			return err
		}
	}
	return nil
}

func postMatchesPublicQuery(p *Post, q string) bool {
	ql := strings.ToLower(strings.TrimSpace(q))
	if ql == "" {
		return true
	}
	return strings.Contains(strings.ToLower(p.Title), ql) ||
		strings.Contains(strings.ToLower(p.Excerpt), ql) ||
		strings.Contains(strings.ToLower(p.Slug), ql) ||
		strings.Contains(strings.ToLower(p.PublicText), ql)
}

func normalizeMediaURL(p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "/") {
		return p
	}
	return "/uploads/" + strings.TrimPrefix(p, "uploads/")
}

func (s *PostService) GetByID(id string) (*Post, error) {
	row := s.db.QueryRow(postSelectSQL+` WHERE p.id = ? LIMIT 1`, id)
	p, err := scanPost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = s.hydrateTaxonomies([]*Post{p})
	return p, nil
}

func (s *PostService) GetBySlug(slug, postType string, publishedOnly bool) (*Post, error) {
	return s.GetBySlugInLocale("", slug, postType, publishedOnly)
}

// GetBySlugInLocale finds a slug in one language. An empty locale preserves the legacy lookup.
func (s *PostService) GetBySlugInLocale(locale, slug, postType string, publishedOnly bool) (*Post, error) {
	q := postSelectSQL + ` WHERE p.slug = ? AND p.post_type = ?`
	args := []any{slug, postType}
	if locale != "" {
		q += ` AND p.locale = ?`
		args = append(args, locale)
	}
	if publishedOnly {
		q += ` AND p.status = 'published'`
	}
	q += ` LIMIT 1`
	row := s.db.QueryRow(q, args...)
	p, err := scanPost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = s.hydrateTaxonomies([]*Post{p})
	return p, nil
}

// GetByExternalID returns the post or page associated with (externalSource, externalID), or nil.
func (s *PostService) GetByExternalID(externalSource, externalID string) (*Post, error) {
	externalSource = strings.TrimSpace(externalSource)
	externalID = strings.TrimSpace(externalID)
	if externalSource == "" || externalID == "" {
		return nil, nil
	}
	row := s.db.QueryRow(postSelectSQL+` WHERE p.external_source = ? AND p.external_id = ? LIMIT 1`, externalSource, externalID)
	p, err := scanPost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := s.hydrateTaxonomies([]*Post{p}); err != nil {
		return nil, err
	}
	return p, nil
}

// SetExternalRef records external migration/sync identifiers on an existing post or page.
func (s *PostService) SetExternalRef(id, externalSource, externalID, externalURL string) error {
	id = strings.TrimSpace(id)
	externalSource = strings.TrimSpace(externalSource)
	externalID = strings.TrimSpace(externalID)
	externalURL = strings.TrimSpace(externalURL)
	if id == "" || (externalSource == "" && externalID == "" && externalURL == "") {
		return nil
	}
	if externalSource != "" && externalID != "" {
		if externalURL != "" {
			_, err := s.db.Exec(
				`UPDATE posts SET external_source = ?, external_id = ?, external_url = ? WHERE id = ?`,
				externalSource, externalID, externalURL, id,
			)
			return err
		}
		_, err := s.db.Exec(
			`UPDATE posts SET external_source = ?, external_id = ? WHERE id = ?`,
			externalSource, externalID, id,
		)
		return err
	}
	if externalURL != "" {
		_, err := s.db.Exec(`UPDATE posts SET external_url = ? WHERE id = ?`, externalURL, id)
		return err
	}
	return nil
}

func postOrderBy(f PostFilter) string {
	if f.OrderByID {
		return ` ORDER BY p.id ASC`
	}
	if strings.EqualFold(strings.TrimSpace(f.Sort), "oldest") {
		return ` ORDER BY COALESCE(p.published_at, p.created_at) ASC, p.created_at ASC, p.id ASC`
	}
	if strings.EqualFold(strings.TrimSpace(f.Sort), "newest") {
		return ` ORDER BY COALESCE(p.published_at, p.created_at) DESC, p.created_at DESC, p.id ASC`
	}
	if f.PostType == "page" {
		return ` ORDER BY p.sort_order ASC, p.title ASC, p.created_at DESC, p.id ASC`
	}
	return ` ORDER BY COALESCE(p.published_at, p.created_at) DESC, p.created_at DESC, p.id ASC`
}

func (s *PostService) List(f PostFilter) ([]*Post, int, error) {
	where, args := buildPostWhere(f)

	var total int
	countSQL := `SELECT COUNT(DISTINCT p.id) FROM posts p` + where
	if err := s.db.QueryRow(countSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	posts, skipped, err := s.queryPosts(f, where, args)
	if err != nil {
		return nil, 0, err
	}
	if skipped > 0 {
		total -= skipped
		if total < len(posts) {
			total = len(posts)
		}
	}
	return posts, total, nil
}

// ListLimit returns matching posts without running a COUNT(*) query.
// It is intended for LIMIT N+1 has_more checks on the public search API.
func (s *PostService) ListLimit(f PostFilter) ([]*Post, error) {
	where, args := buildPostWhere(f)
	posts, _, err := s.queryPosts(f, where, args)
	return posts, err
}

func (s *PostService) queryPosts(f PostFilter, where string, args []any) ([]*Post, int, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	query := postSelectSQL + where + postOrderBy(f) + fmt.Sprintf(" LIMIT %d OFFSET %d", limit, offset)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var posts []*Post
	skipped := 0
	publicQuery := ""
	if f.PublicSearch {
		publicQuery = strings.TrimSpace(f.Query)
	}
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, 0, err
		}
		if publicQuery != "" && p.HasReaderGate && !postMatchesPublicQuery(p, publicQuery) {
			skipped++
			continue
		}
		posts = append(posts, p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	_ = s.hydrateTaxonomies(posts)
	return posts, skipped, nil
}

// ListAll paginates deterministically through all posts matching f without a fixed row cap.
func (s *PostService) ListAll(f PostFilter) ([]*Post, error) {
	pageSize := f.Limit
	if pageSize <= 0 {
		pageSize = 500
	}
	f.Limit = pageSize
	f.Offset = 0
	f.OrderByID = true
	var all []*Post
	for {
		batch, total, err := s.List(f)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) == 0 || len(all) >= total {
			break
		}
		f.Offset += len(batch)
	}
	return all, nil
}

func buildPostWhere(f PostFilter) (string, []any) {
	var joins []string
	var conds []string
	var args []any

	if f.Slug != "" {
		conds = append(conds, `p.slug = ?`)
		args = append(args, f.Slug)
	}
	if f.Locale != "" {
		conds = append(conds, `p.locale = ?`)
		args = append(args, f.Locale)
	}
	if f.TranslationGroupID != "" {
		conds = append(conds, `p.translation_group_id = ?`)
		args = append(args, f.TranslationGroupID)
	}
	if f.CategoryID != "" {
		joins = append(joins, ` INNER JOIN post_categories pc ON pc.post_id = p.id`)
		conds = append(conds, `pc.category_id = ?`)
		args = append(args, f.CategoryID)
	}
	if f.TagID != "" {
		joins = append(joins, ` INNER JOIN post_tags pt ON pt.post_id = p.id`)
		conds = append(conds, `pt.tag_id = ?`)
		args = append(args, f.TagID)
	}
	if f.PostType != "" {
		conds = append(conds, `p.post_type = ?`)
		args = append(args, f.PostType)
	}
	switch f.Status {
	case "":
		conds = append(conds, `p.status != 'trash'`)
	case "all":
		// no status filter
	default:
		conds = append(conds, `p.status = ?`)
		args = append(args, f.Status)
	}
	if f.AuthorID != "" {
		conds = append(conds, `p.author_id = ?`)
		args = append(args, f.AuthorID)
	}
	if f.ParentID != "" {
		conds = append(conds, `p.parent_id = ?`)
		args = append(args, f.ParentID)
	}
	if f.YearMonth != "" {
		conds = append(conds, `substr(COALESCE(p.published_at, p.created_at), 1, 7) = ?`)
		args = append(args, f.YearMonth)
	}
	if len(f.PageIDs) > 0 {
		placeholders := make([]string, len(f.PageIDs))
		for i, id := range f.PageIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		conds = append(conds, `p.id IN (`+strings.Join(placeholders, ",")+`)`)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		if f.PublicSearch {
			conds = append(conds, `(LOWER(COALESCE(p.title, '')) LIKE ? OR LOWER(COALESCE(p.excerpt, '')) LIKE ? OR LOWER(COALESCE(p.slug, '')) LIKE ? OR `+
				`LOWER(COALESCE(p.public_text, '')) LIKE ? OR `+
				`(COALESCE(p.has_reader_gate, 0) = 0 AND COALESCE(p.public_text, '') = '' AND LOWER(COALESCE(p.body_markdown, '')) LIKE ?) OR `+
				`(COALESCE(p.has_reader_gate, 0) = 0 AND COALESCE(p.public_text, '') = '' AND COALESCE(p.body_markdown, '') = '' AND LOWER(COALESCE(p.body, '')) LIKE ? AND LOWER(COALESCE(p.body, '')) NOT LIKE '%"type":"doc"%' AND LOWER(COALESCE(p.body, '')) NOT LIKE '%"type": "doc"%'))`)
			args = append(args, like, like, like, like, like, like)
		} else {
			conds = append(conds, `(LOWER(COALESCE(p.title, '')) LIKE ? OR LOWER(COALESCE(p.excerpt, '')) LIKE ? OR LOWER(COALESCE(p.body, '')) LIKE ? OR LOWER(COALESCE(p.slug, '')) LIKE ?)`)
			args = append(args, like, like, like, like)
		}
	}

	var b strings.Builder
	for _, j := range joins {
		b.WriteString(j)
	}
	if len(conds) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(conds, " AND "))
	}
	return b.String(), args
}

// PublishedPageSubtreeIDs returns the published page IDs in the subtree rooted at
// parentSlug (including the parent page itself). It returns nil when the parent
// page does not exist in the requested locale.
func (s *PostService) PublishedPageSubtreeIDs(locale, parentSlug string) (_ []string, err error) {
	root, err := s.GetBySlugInLocale(locale, strings.Trim(parentSlug, "/"), "page", true)
	if err != nil || root == nil {
		return nil, err
	}
	query := `SELECT id, COALESCE(parent_id, '') FROM posts WHERE post_type = 'page' AND status = 'published'`
	var args []any
	if locale != "" {
		query += ` AND locale = ?`
		args = append(args, locale)
	}
	query += ` ORDER BY id ASC`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	children := map[string][]string{}
	for rows.Next() {
		var id, parentID string
		if err := rows.Scan(&id, &parentID); err != nil {
			return nil, err
		}
		children[parentID] = append(children[parentID], id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []string{root.ID}
	seen := map[string]bool{root.ID: true}
	for i := 0; i < len(out); i++ {
		for _, childID := range children[out[i]] {
			if !seen[childID] {
				seen[childID] = true
				out = append(out, childID)
			}
		}
	}
	return out, nil
}

// Create inserts a new post or page, syncs taxonomies and SEO meta, and stores an initial revision.
func (s *PostService) Create(in PostInput) (*Post, error) {
	return s.CreateContext(context.Background(), in)
}

func (s *PostService) CreateContext(ctx context.Context, in PostInput) (*Post, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("title is required")
	}
	postType := in.PostType
	if postType != "page" {
		postType = "post"
	}
	status := normalizePostStatus(in.Status)
	locale, err := resolveContentLocale(s.db, in.Locale)
	if err != nil {
		return nil, err
	}
	slug, parentID, err := s.postSlug(nil, in, postType, locale, in.Title)
	if err != nil {
		return nil, err
	}
	if !in.StrictSlug || strings.TrimSpace(in.Slug) == "" {
		slug, err = s.ensureUniqueSlug(slug, postType, locale, "")
		if err != nil {
			return nil, err
		}
	}
	if err := s.validatePostTermLocales(nil, locale, in.CategoryIDs, in.TagIDs); err != nil {
		return nil, err
	}

	now := core.NowUTC()
	publishedAt := core.NormalizeUTCTimestamp(in.PublishedAt)
	scheduledAt := core.NormalizeUTCTimestamp(in.ScheduledAt)
	if status == "published" && publishedAt == "" {
		publishedAt = now
	}
	excerpt := strings.TrimSpace(in.Excerpt)

	extSrc := strings.TrimSpace(in.ExternalSource)
	extID := strings.TrimSpace(in.ExternalID)
	extURL := strings.TrimSpace(in.ExternalURL)
	var extSrcVal, extIDVal any
	if extSrc != "" && extID != "" {
		extSrcVal = extSrc
		extIDVal = extID
	}

	preparedBody, hasGate, err := PrepareBodyForSave(in.Body, "")
	if err != nil {
		return nil, fmt.Errorf("prepare post body: %w", err)
	}
	in.Body = preparedBody
	hasGateInt := 0
	if hasGate {
		hasGateInt = 1
	}
	publicText := PlainTextFromPost(in.Body, in.BodyMarkdown)

	id := core.NewID()
	groupID := strings.TrimSpace(in.TranslationGroupID)
	newGroup := groupID == ""
	if newGroup {
		groupID = id
		if err := s.db.AddTranslationGroup(groupID, postType); err != nil {
			return nil, err
		}
	} else if err := s.validateTranslationGroup(groupID, postType); err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO posts (
			id, slug, title, body, body_markdown, excerpt,
			post_type, status, author_id, parent_id, sort_order, template, layout,
			locale, translation_group_id, published_at, scheduled_at, created_at, updated_at,
			external_source, external_id, external_url,
			has_reader_gate, public_text
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, slug, strings.TrimSpace(in.Title), core.NullIfBlank(in.Body), core.NullIfBlank(in.BodyMarkdown), core.NullIfBlank(excerpt),
		postType, status, core.NullIfBlank(in.AuthorID), core.NullIfBlank(parentID), in.SortOrder, core.NullIfBlank(in.Template), core.NullIfBlank(in.Layout),
		locale, groupID, core.NullIfBlank(publishedAt), core.NullIfBlank(scheduledAt), now, now,
		extSrcVal, extIDVal, core.NullIfBlank(extURL),
		hasGateInt, core.NullIfBlank(publicText))
	if err != nil {
		if newGroup {
			if cleanupErr := s.db.RemoveUnusedTranslationGroup(groupID); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
		if extSrc != "" && extID != "" {
			if existing, findErr := s.GetByExternalID(extSrc, extID); findErr == nil && existing != nil {
				return nil, &DuplicateExternalRefError{Existing: existing, Err: err}
			}
		}
		return nil, s.postWriteConflict(err, id, groupID, postType, locale, slug)
	}

	p, err := s.finishPostSave(id, postType, in)
	s.emitPostChange(ctx, &Post{ID: id, PostType: postType, Slug: slug, Locale: locale, TranslationGroupID: groupID}, status, now)
	return p, err
}

// Update updates an existing post or page and optionally appends a revision.
func (s *PostService) Update(id string, in PostInput) (*Post, error) {
	return s.UpdateContext(context.Background(), id, in)
}

func (s *PostService) UpdateContext(ctx context.Context, id string, in PostInput) (*Post, error) {
	for range postWriteAttempts {
		p, err := s.updatePost(ctx, id, in)
		if in.ExpectedVersion > 0 || !errors.Is(err, ErrVersionConflict) {
			return p, err
		}
	}
	return nil, ErrVersionConflict
}

func (s *PostService) updatePost(ctx context.Context, id string, in PostInput) (*Post, error) {
	existing, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, errors.New("post not found")
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = existing.Title
	}
	postType := existing.PostType
	if in.PostType == "post" || in.PostType == "page" {
		postType = in.PostType
	}
	locale := existing.Locale
	if strings.TrimSpace(in.Locale) != "" {
		locale, err = resolveContentLocale(s.db, in.Locale)
		if err != nil {
			return nil, err
		}
	}
	groupID := strings.TrimSpace(in.TranslationGroupID)
	if groupID == "" {
		groupID = existing.TranslationGroupID
	}
	if groupID != existing.TranslationGroupID || postType != existing.PostType {
		if err := s.validateTranslationGroup(groupID, postType); err != nil {
			return nil, err
		}
	}
	if locale != existing.Locale && existing.PostType == "page" {
		if err := s.checkHomePageLocale(ctx, existing.ID, locale); err != nil {
			return nil, err
		}
	}
	if postType == "page" && locale != existing.Locale {
		var child int
		err := s.db.QueryRow(`SELECT 1 FROM posts WHERE parent_id = ? LIMIT 1`, id).Scan(&child)
		if err == nil {
			return nil, errors.New("cannot change the language of a page with child pages")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	status := normalizePostStatus(in.Status)
	slug, parentID, err := s.postSlug(existing, in, postType, locale, title)
	if err != nil {
		return nil, err
	}
	if err := s.validatePostTermLocales(existing, locale, in.CategoryIDs, in.TagIDs); err != nil {
		return nil, err
	}
	if !in.StrictSlug && (slug != existing.Slug || locale != existing.Locale || postType != existing.PostType) {
		slug, err = s.ensureUniqueSlug(slug, postType, locale, id)
		if err != nil {
			return nil, err
		}
	}

	now := core.NowUTC()
	publishedAt := core.NormalizeUTCTimestamp(in.PublishedAt)
	if publishedAt == "" {
		publishedAt = core.NormalizeUTCTimestamp(existing.PublishedAt)
	}
	if status == "published" && publishedAt == "" {
		publishedAt = now
	}
	scheduledAt := core.NormalizeUTCTimestamp(in.ScheduledAt)
	extSrc := strings.TrimSpace(in.ExternalSource)
	extID := strings.TrimSpace(in.ExternalID)
	extURL := strings.TrimSpace(in.ExternalURL)

	preparedBody, hasGate, err := PrepareBodyForSave(in.Body, existing.Body)
	if err != nil {
		return nil, fmt.Errorf("prepare post body: %w", err)
	}
	in.Body = preparedBody
	hasGateInt := 0
	if hasGate {
		hasGateInt = 1
	}
	publicText := PlainTextFromPost(in.Body, in.BodyMarkdown)

	updateArgs := []any{
		slug, title, core.NullIfBlank(in.Body), core.NullIfBlank(in.BodyMarkdown), core.NullIfBlank(strings.TrimSpace(in.Excerpt)),
		postType, status, locale, groupID, core.NullIfBlank(parentID), in.SortOrder, core.NullIfBlank(in.Template), core.NullIfBlank(in.Layout),
		core.NullIfBlank(publishedAt), core.NullIfBlank(scheduledAt), now,
		core.NullIfBlank(extSrc), core.NullIfBlank(extID), core.NullIfBlank(extURL),
		hasGateInt, core.NullIfBlank(publicText), id,
	}
	extSrcExpr := `external_source = COALESCE(?, external_source)`
	if in.SetExternalSource {
		extSrcExpr = `external_source = ?`
	}
	extIDExpr := `external_id = COALESCE(?, external_id)`
	if in.SetExternalID {
		extIDExpr = `external_id = ?`
	}
	extURLExpr := `external_url = COALESCE(?, external_url)`
	if in.SetExternalURL {
		extURLExpr = `external_url = ?`
	}
	extRefSQL := extSrcExpr + `, ` + extIDExpr + `, ` + extURLExpr + `,`
	updateSQL := `
		UPDATE posts SET
			slug = ?, title = ?, body = ?, body_markdown = ?, excerpt = ?,
			post_type = ?, status = ?, locale = ?, translation_group_id = ?, parent_id = ?, sort_order = ?, template = ?, layout = ?,
			published_at = ?, scheduled_at = ?, updated_at = ?,
			` + extRefSQL + `
			has_reader_gate = ?, public_text = ?, version = COALESCE(version, 1) + 1
		WHERE id = ?`
	version := in.ExpectedVersion
	if version == 0 && s.tracksPostEvents(ctx) {
		version = existing.Version
	}
	if version > 0 && version != existing.Version {
		return nil, ErrVersionConflict
	}
	if err := s.execPostWrite(ctx, version, updateSQL, updateArgs...); err != nil {
		if errors.Is(err, ErrVersionConflict) {
			return nil, err
		}
		if extSrc != "" && extID != "" {
			if dup, lookupErr := s.GetByExternalID(extSrc, extID); lookupErr == nil && dup != nil && dup.ID != id {
				return nil, &DuplicateExternalRefError{Existing: dup, Err: err}
			}
		}
		return nil, s.postWriteConflict(err, id, groupID, postType, locale, slug)
	}
	if postType == "page" && slug != existing.Slug {
		s.cascadeChildPageSlugs(ctx, id, existing.Slug, slug)
	}

	in.Title = title
	p, err := s.finishPostSave(id, postType, in)
	existing.PostType, existing.Slug, existing.Locale, existing.TranslationGroupID = postType, slug, locale, groupID
	s.emitPostChange(ctx, existing, status, now)
	return p, err
}

// finishPostSave runs independent follow-up writes even if one fails. The post
// has already been persisted, so revisions and cache invalidation must still run.
func (s *PostService) finishPostSave(id, postType string, in PostInput) (*Post, error) {
	var failures []error
	if in.CategoryIDs != nil {
		if err := s.syncCategories(id, in.CategoryIDs); err != nil {
			failures = append(failures, fmt.Errorf("save categories: %w", err))
		}
	}
	if in.TagIDs != nil {
		if err := s.syncTags(id, in.TagIDs); err != nil {
			failures = append(failures, fmt.Errorf("save tags: %w", err))
		}
	}
	if err := s.upsertSEOMeta(postType, id, in.OGImageID, in.SEOTitle, in.MetaDescription, in.CanonicalURL, in.Robots); err != nil {
		failures = append(failures, fmt.Errorf("save SEO metadata: %w", err))
	}
	if in.SaveRevision {
		if err := s.createRevision(id, in.Title, in.Body, in.BodyMarkdown, in.AuthorID); err != nil {
			failures = append(failures, fmt.Errorf("save revision: %w", err))
		}
	}
	s.notifyChange()

	p, err := s.GetByID(id)
	if err != nil {
		failures = append(failures, fmt.Errorf("reload saved content: %w", err))
	} else if p == nil {
		failures = append(failures, errors.New("saved content no longer exists"))
	}
	if err := errors.Join(failures...); err != nil {
		return p, &PartialPostSaveError{PostID: id, Err: err}
	}
	return p, nil
}

// ErrAutosaveRequiresDraft is returned when autosave is attempted on a non-draft post.
var ErrAutosaveRequiresDraft = errors.New("autosave is only allowed for draft posts")

// Autosave updates title, body, and excerpt for the given draft post and records a revision.
func (s *PostService) Autosave(id, title, body, excerpt, authorID string) error {
	return s.AutosaveContext(context.Background(), id, title, body, excerpt, authorID)
}

func (s *PostService) AutosaveContext(ctx context.Context, id, title, body, excerpt, authorID string) error {
	existing, err := s.GetByID(id)
	if err != nil {
		return err
	}
	if existing == nil {
		return errors.New("post not found")
	}
	if existing.Status != "draft" {
		return ErrAutosaveRequiresDraft
	}
	preparedBody, hasGate, err := PrepareBodyForSave(body, existing.Body)
	if err != nil {
		return err
	}
	hasGateInt := 0
	if hasGate {
		hasGateInt = 1
	}
	publicText := PlainTextFromPost(preparedBody, "")
	now := core.NowUTC()
	err = s.execPostWrite(ctx, existing.Version, `UPDATE posts SET title = ?, body = ?, excerpt = ?, updated_at = ?, has_reader_gate = ?, public_text = ?, version = COALESCE(version, 1) + 1 WHERE id = ?`,
		strings.TrimSpace(title), core.NullIfBlank(preparedBody), core.NullIfBlank(strings.TrimSpace(excerpt)), now, hasGateInt, core.NullIfBlank(publicText), id)
	if err != nil {
		return err
	}
	revisionErr := s.createRevision(id, title, preparedBody, "", authorID)
	s.notifyChange()
	if revisionErr != nil {
		return &PartialPostSaveError{PostID: id, Err: fmt.Errorf("save revision: %w", revisionErr)}
	}
	return nil
}

func (s *PostService) Trash(id string) error {
	return s.TrashContext(context.Background(), id)
}

func (s *PostService) TrashContext(ctx context.Context, id string) error {
	return s.setPostStatus(ctx, id, "trash")
}

func (s *PostService) Restore(id string) error {
	return s.RestoreContext(context.Background(), id)
}

func (s *PostService) RestoreContext(ctx context.Context, id string) error {
	return s.setPostStatus(ctx, id, "draft")
}

func (s *PostService) setPostStatus(ctx context.Context, id, status string) error {
	return s.applyPostAction(ctx, id, status, func(now string, version int) error {
		return s.execPostWrite(ctx, version, `UPDATE posts SET status = ?, updated_at = ?, version = COALESCE(version, 1) + 1 WHERE id = ?`, status, now, id)
	})
}

func (s *PostService) Delete(id string) error {
	return s.DeleteContext(context.Background(), id)
}

func (s *PostService) DeleteContext(ctx context.Context, id string) error {
	if err := s.applyPostAction(ctx, id, "deleted", func(_ string, version int) error {
		return s.execPostWrite(ctx, version, `DELETE FROM posts WHERE id = ?`, id)
	}); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM seo_meta WHERE target_id = ?`, id); err != nil {
		return fmt.Errorf("%w: %w", ErrPostDeleteCleanup, err)
	}
	return nil
}

func (s *PostService) ListRevisions(postID string, limit int) ([]*PostRevision, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT id, post_id, title, body, body_markdown, author_id, created_at
		FROM post_revisions WHERE post_id = ? ORDER BY created_at DESC LIMIT ?
	`, postID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PostRevision
	for rows.Next() {
		var r PostRevision
		var body, bodyMD, authorID sql.NullString
		if err := rows.Scan(&r.ID, &r.PostID, &r.Title, &body, &bodyMD, &authorID, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Body = body.String
		r.BodyMarkdown = bodyMD.String
		r.AuthorID = authorID.String
		out = append(out, &r)
	}
	return out, rows.Err()
}

// CountRevisions returns the total number of saved revisions for postID.
func (s *PostService) CountRevisions(postID string) (int, error) {
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM post_revisions WHERE post_id = ?`, postID).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// GetRevision returns a single revision belonging to postID, or nil if not found.
func (s *PostService) GetRevision(postID, revID string) (*PostRevision, error) {
	var r PostRevision
	var body, bodyMD, authorID sql.NullString
	err := s.db.QueryRow(`
		SELECT id, post_id, title, body, body_markdown, author_id, created_at
		FROM post_revisions WHERE id = ? AND post_id = ? LIMIT 1
	`, revID, postID).Scan(&r.ID, &r.PostID, &r.Title, &body, &bodyMD, &authorID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Body = body.String
	r.BodyMarkdown = bodyMD.String
	r.AuthorID = authorID.String
	return &r, nil
}

// RestoreRevision saves the current post state as a safety revision and restores title & body from revID.
func (s *PostService) RestoreRevision(postID, revID, authorID string) (*Post, error) {
	return s.RestoreRevisionFiltered(postID, revID, authorID, nil)
}

// RestoreRevisionFiltered restores a revision while allowing callers to sanitize the restored body (e.g. RBAC block filtering).
func (s *PostService) RestoreRevisionFiltered(postID, revID, authorID string, filterBody func(string) string) (*Post, error) {
	return s.RestoreRevisionContext(context.Background(), postID, revID, authorID, filterBody)
}

func (s *PostService) RestoreRevisionContext(ctx context.Context, postID, revID, authorID string, filterBody func(string) string) (*Post, error) {
	return s.RestoreRevisionExpectedVersionContext(ctx, postID, revID, authorID, 0, filterBody)
}

// RestoreRevisionExpectedVersionContext restores revID onto postID, verifying
// expectedVersion (when > 0) so concurrent status/version changes between
// authorization and write fail with ErrVersionConflict.
func (s *PostService) RestoreRevisionExpectedVersionContext(ctx context.Context, postID, revID, authorID string, expectedVersion int, filterBody func(string) string) (*Post, error) {
	existing, err := s.GetByID(postID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, errors.New("post not found")
	}
	if expectedVersion > 0 && existing.Version != expectedVersion {
		return nil, ErrVersionConflict
	}
	rev, err := s.GetRevision(postID, revID)
	if err != nil {
		return nil, err
	}
	if rev == nil {
		return nil, errors.New("revision not found")
	}
	restoredBody := rev.Body
	if filterBody != nil {
		restoredBody = filterBody(restoredBody)
	}

	preparedBody, hasGate, err := PrepareBodyForSave(restoredBody, existing.Body)
	if err != nil {
		return nil, err
	}
	hasGateInt := 0
	if hasGate {
		hasGateInt = 1
	}
	publicText := PlainTextFromPost(preparedBody, rev.BodyMarkdown)
	now := core.NowUTC()
	ver := existing.Version
	if expectedVersion > 0 {
		ver = expectedVersion
	}
	err = s.execPostWrite(ctx, ver, `
		UPDATE posts SET title = ?, body = ?, body_markdown = ?, updated_at = ?, has_reader_gate = ?, public_text = ?, version = COALESCE(version, 1) + 1 WHERE id = ?
	`, rev.Title, core.NullIfBlank(preparedBody), core.NullIfBlank(rev.BodyMarkdown), now, hasGateInt, core.NullIfBlank(publicText), postID)
	if err != nil {
		return nil, err
	}
	revisionErr := s.createRevision(existing.ID, existing.Title, existing.Body, existing.BodyMarkdown, authorID)
	s.notifyChange()
	s.emitPostChange(ctx, existing, existing.Status, now)
	p, reloadErr := s.GetByID(postID)
	if err := errors.Join(revisionErr, reloadErr); err != nil {
		return p, &PartialPostSaveError{PostID: postID, Err: err}
	}
	return p, nil
}

// RelatedPosts returns published posts sharing categories or tags with postID (fallback: latest).
func (s *PostService) RelatedPosts(postID string, limit int) ([]*Post, error) {
	if limit <= 0 {
		limit = 4
	}
	rows, err := s.db.Query(postSelectSQL+`
		WHERE p.post_type = 'post' AND p.status = 'published' AND p.id != ?
		  AND p.locale = (SELECT locale FROM posts WHERE id = ?)
		  AND (
		    p.id IN (
		      SELECT pc2.post_id FROM post_categories pc1
		      JOIN post_categories pc2 ON pc1.category_id = pc2.category_id
		      WHERE pc1.post_id = ?
		    )
		    OR p.id IN (
		      SELECT pt2.post_id FROM post_tags pt1
		      JOIN post_tags pt2 ON pt1.tag_id = pt2.tag_id
		      WHERE pt1.post_id = ?
		    )
		  )
		ORDER BY COALESCE(p.published_at, p.created_at) DESC
		LIMIT ?
	`, postID, postID, postID, postID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	_ = s.hydrateTaxonomies(out)
	return out, rows.Err()
}

// ArchiveMonths returns monthly published post counts ordered newest first.
func (s *PostService) ArchiveMonths(limit int) ([]ArchiveMonth, error) {
	return s.ArchiveMonthsInLocale("", limit)
}

func (s *PostService) ArchiveMonthsInLocale(locale string, limit int) ([]ArchiveMonth, error) {
	if limit <= 0 {
		limit = 12
	}
	query := `SELECT substr(COALESCE(published_at, created_at), 1, 7) AS ym, COUNT(*) AS cnt
		FROM posts WHERE post_type = 'post' AND status = 'published'`
	var args []any
	if locale != "" {
		query += ` AND locale = ?`
		args = append(args, locale)
	}
	args = append(args, limit)
	rows, err := s.db.Query(query+` GROUP BY ym ORDER BY ym DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ArchiveMonth
	for rows.Next() {
		var ym string
		var cnt int
		if err := rows.Scan(&ym, &cnt); err != nil {
			return nil, err
		}
		parts := strings.Split(ym, "-")
		m := ArchiveMonth{YearMonth: ym, Count: cnt}
		if len(parts) == 2 {
			m.Year = parts[0]
			m.Month = parts[1]
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PublishDueScheduled transitions due scheduled posts into published status.
func (s *PostService) PublishDueScheduled() (int64, error) {
	return s.PublishDueScheduledContext(context.Background())
}

func (s *PostService) PublishDueScheduledContext(ctx context.Context) (int64, error) {
	ctx = WithPostEventSource(ctx, PostSourceScheduler)
	now := core.NowUTC()
	if s.tracksPostEvents(ctx) {
		return s.publishScheduledWithEvents(ctx, now)
	}
	res, err := s.db.ExecContext(ctx, publishScheduledSQL, now, now, now)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		s.notifyChange()
	}
	return n, err
}

// CountByTypeStatus returns dashboard counts.
func (s *PostService) CountByTypeStatus(postType, status string) int {
	var n int
	if status == "" {
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM posts WHERE post_type = ? AND status != 'trash'`, postType).Scan(&n)
	} else {
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM posts WHERE post_type = ? AND status = ?`, postType, status).Scan(&n)
	}
	return n
}

func (s *PostService) hydrateTaxonomies(posts []*Post) error {
	if len(posts) == 0 {
		return nil
	}
	byID := make(map[string]*Post, len(posts))
	placeholders := make([]string, len(posts))
	args := make([]any, len(posts))
	for i, p := range posts {
		byID[p.ID] = p
		placeholders[i] = "?"
		args[i] = p.ID
	}
	inClause := strings.Join(placeholders, ",")

	// Categories
	rows, err := s.db.Query(`
		SELECT pc.post_id, c.id, c.slug, c.name, c.description, c.parent_id, c.locale, c.sort_order, c.created_at
		FROM post_categories pc
		JOIN categories c ON c.id = pc.category_id
		WHERE pc.post_id IN (`+inClause+`)
		ORDER BY c.sort_order ASC, c.name ASC
	`, args...)
	if err == nil {
		for rows.Next() {
			var postID string
			var c Category
			var desc, parent sql.NullString
			if err := rows.Scan(&postID, &c.ID, &c.Slug, &c.Name, &desc, &parent, &c.Locale, &c.SortOrder, &c.CreatedAt); err == nil {
				c.Description = desc.String
				c.ParentID = parent.String
				if p, ok := byID[postID]; ok {
					p.Categories = append(p.Categories, &c)
				}
			}
		}
		_ = rows.Close()
	}

	// Tags
	tRows, err := s.db.Query(`
		SELECT pt.post_id, t.id, t.slug, t.name, t.locale, t.created_at
		FROM post_tags pt
		JOIN tags t ON t.id = pt.tag_id
		WHERE pt.post_id IN (`+inClause+`)
		ORDER BY t.name ASC
	`, args...)
	if err == nil {
		for tRows.Next() {
			var postID string
			var t Tag
			if err := tRows.Scan(&postID, &t.ID, &t.Slug, &t.Name, &t.Locale, &t.CreatedAt); err == nil {
				if p, ok := byID[postID]; ok {
					p.Tags = append(p.Tags, &t)
				}
			}
		}
		_ = tRows.Close()
	}
	return nil
}

func (s *PostService) syncCategories(postID string, ids []string) error {
	return s.replaceTermLinks("post_categories", "category_id", postID, ids)
}

func (s *PostService) syncTags(postID string, ids []string) error {
	return s.replaceTermLinks("post_tags", "tag_id", postID, ids)
}

// replaceTermLinks swaps a post's category/tag links in one transaction so a failed
// insert never leaves the post with its links deleted.
func (s *PostService) replaceTermLinks(table, column, postID string, ids []string) (err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	if _, err = tx.Exec(`DELETE FROM `+table+` WHERE post_id = ?`, postID); err != nil {
		return fmt.Errorf("clear %s: %w", table, err)
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err = tx.Exec(`INSERT OR IGNORE INTO `+table+` (post_id, `+column+`) VALUES (?, ?)`, postID, id); err != nil {
			return fmt.Errorf("link %s %s: %w", table, id, err)
		}
	}
	return tx.Commit()
}

func (s *PostService) upsertSEOMeta(targetType, targetID, ogImageID, seoTitle, metaDesc, canonicalURL, robots string) error {
	if ogImageID == "" && seoTitle == "" && metaDesc == "" && canonicalURL == "" && robots == "" {
		_, err := s.db.Exec(`DELETE FROM seo_meta WHERE target_type = ? AND target_id = ?`, targetType, targetID)
		return err
	}
	now := core.NowUTC()
	_, err := s.db.Exec(`
		INSERT INTO seo_meta (id, target_type, target_id, seo_title, meta_description, canonical_url, og_image_id, robots, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target_type, target_id) DO UPDATE SET
			seo_title = excluded.seo_title,
			meta_description = excluded.meta_description,
			canonical_url = excluded.canonical_url,
			og_image_id = excluded.og_image_id,
			robots = excluded.robots,
			updated_at = excluded.updated_at
	`, core.NewID(), targetType, targetID, core.NullIfBlank(seoTitle), core.NullIfBlank(metaDesc), core.NullIfBlank(canonicalURL), core.NullIfBlank(ogImageID), core.NullIfBlank(robots), now, now)
	return err
}

func (s *PostService) createRevision(postID, title, body, bodyMD, authorID string) error {
	_, err := s.db.Exec(`
		INSERT INTO post_revisions (id, post_id, title, body, body_markdown, author_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, core.NewID(), postID, title, core.NullIfBlank(body), core.NullIfBlank(bodyMD), core.NullIfBlank(authorID), core.NowUTC())
	return err
}

func (s *PostService) ensureUniqueSlug(baseSlug, postType, locale, excludeID string) (string, error) {
	candidate := baseSlug
	for i := 2; i < 100; i++ {
		var exists int
		err := s.db.QueryRow(`SELECT 1 FROM posts WHERE slug = ? AND post_type = ? AND locale = ? AND id <> ? LIMIT 1`,
			candidate, postType, locale, excludeID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
		candidate = fmt.Sprintf("%s-%d", baseSlug, i)
	}
	return baseSlug + "-" + core.NewID()[:6], nil
}

func normalizePostStatus(s string) string {
	switch s {
	case "published", "draft", "scheduled", "trash":
		return s
	default:
		return "draft"
	}
}

func (s *PostService) resolvePageSlugAndParent(selfID, rawSlug, title, parentID, locale string) (string, string, error) {
	parentID = strings.TrimSpace(parentID)
	rawSlug = strings.Trim(strings.TrimSpace(rawSlug), "/")
	titleFallback := Slugify(title, "page")

	if parentID == "" {
		full := SlugifyPath(rawSlug, titleFallback)
		if IsReservedRootSlug(full) {
			return "", "", fmt.Errorf("page slug %q uses a reserved system path", full)
		}
		if err := s.db.CheckPublicLocalePath(full); err != nil {
			return "", "", err
		}
		return full, "", nil
	}

	if selfID != "" && parentID == selfID {
		return "", "", errors.New("a page cannot be its own parent")
	}
	parent, err := s.GetByID(parentID)
	if err != nil {
		return "", "", err
	}
	if parent == nil || parent.PostType != "page" {
		return "", "", errors.New("selected parent page does not exist")
	}
	if parent.Locale != locale {
		return "", "", errors.New("parent page must have the same language")
	}
	if selfID != "" {
		// Prevent parent cycles
		desc := s.DescendantPageIDs(selfID)
		if desc[parentID] {
			return "", "", errors.New("cannot set a descendant page as parent")
		}
	}

	// Extract leaf segment when a parent page is selected
	leafRaw := rawSlug
	if strings.HasPrefix(leafRaw, parent.Slug+"/") {
		leafRaw = strings.TrimPrefix(leafRaw, parent.Slug+"/")
	}
	if strings.Contains(leafRaw, "/") {
		parts := strings.Split(leafRaw, "/")
		leafRaw = parts[len(parts)-1]
	}
	leaf := Slugify(leafRaw, titleFallback)
	full := strings.Trim(parent.Slug, "/") + "/" + leaf
	if IsReservedRootSlug(full) {
		return "", "", fmt.Errorf("page path %q uses a reserved system path", full)
	}
	if err := s.db.CheckPublicLocalePath(full); err != nil {
		return "", "", err
	}
	return full, parent.ID, nil
}

// PageAncestors returns ancestor pages from root to immediate parent (max 10 levels).
func (s *PostService) PageAncestors(p *Post) []*Post {
	if s == nil || p == nil || p.ParentID == "" {
		return nil
	}
	var chain []*Post
	seen := map[string]bool{p.ID: true}
	curParent := p.ParentID
	for depth := 0; depth < 10 && curParent != ""; depth++ {
		if seen[curParent] {
			break
		}
		seen[curParent] = true
		parent, err := s.GetByID(curParent)
		if err != nil || parent == nil {
			break
		}
		chain = append(chain, parent)
		curParent = parent.ParentID
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

// DescendantPageIDs returns the set of all descendant page IDs beneath pageID.
func (s *PostService) DescendantPageIDs(pageID string) map[string]bool {
	out := map[string]bool{}
	if s == nil || pageID == "" {
		return out
	}
	queue := []string{pageID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		rows, err := s.db.Query(`SELECT id FROM posts WHERE post_type = 'page' AND parent_id = ?`, cur)
		if err != nil {
			continue
		}
		for rows.Next() {
			var cid string
			if rows.Scan(&cid) == nil && cid != "" && !out[cid] {
				out[cid] = true
				queue = append(queue, cid)
			}
		}
		rows.Close()
	}
	return out
}

func (s *PostService) cascadeChildPageSlugs(ctx context.Context, parentID, oldPrefix, newPrefix string) {
	if parentID == "" || oldPrefix == "" || newPrefix == "" || oldPrefix == newPrefix {
		return
	}
	rows, err := s.db.Query(`SELECT `+postEventColumns+` FROM posts WHERE post_type = 'page' AND parent_id = ?`, parentID)
	if err != nil {
		return
	}
	var children []Post
	for rows.Next() {
		var p Post
		if err := scanPostEvent(rows, &p); err == nil {
			children = append(children, p)
		}
	}
	rows.Close()

	now := core.NowUTC()
	for i := range children {
		child := &children[i]
		parts := strings.Split(strings.Trim(child.Slug, "/"), "/")
		leaf := parts[len(parts)-1]
		nextSlug, err := s.ensureUniqueSlug(strings.Trim(newPrefix, "/")+"/"+leaf, "page", child.Locale, child.ID)
		if err != nil || nextSlug == child.Slug {
			continue
		}
		if err := s.execPostWrite(ctx, child.Version, `UPDATE posts SET slug = ?, updated_at = ?, version = COALESCE(version, 1) + 1 WHERE id = ? AND parent_id = ?`, nextSlug, now, child.ID, parentID); err != nil {
			continue
		}
		s.cascadeChildPageSlugs(ctx, child.ID, child.Slug, nextSlug)
		child.Slug = nextSlug
		s.emitPostChange(ctx, child, child.Status, now)
	}
}

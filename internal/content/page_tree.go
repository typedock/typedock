package content

import (
	"context"
	"errors"
	"strings"
)

func pageOrderBySQL(order string) string {
	switch strings.ToLower(strings.TrimSpace(order)) {
	case "sort_order":
		return ` ORDER BY p.sort_order ASC, p.title ASC, p.created_at ASC`
	case "slug":
		return ` ORDER BY p.slug ASC, p.title ASC`
	case "created_asc":
		return ` ORDER BY p.created_at ASC, p.title ASC`
	case "created_desc":
		return ` ORDER BY p.created_at DESC, p.title ASC`
	default:
		return ` ORDER BY p.title ASC, p.created_at ASC`
	}
}

// ListChildPages returns published direct child pages of parentID.
// When parentID is empty, it returns published top-level pages (parent_id IS NULL OR parent_id = ”).
func (s *PostService) ListChildPages(parentID, order string) ([]*Post, error) {
	return s.ListChildPagesInLocale("", parentID, order)
}

func (s *PostService) ListChildPagesInLocale(locale, parentID, order string) ([]*Post, error) {
	var (
		q    string
		args []any
	)
	if strings.TrimSpace(parentID) == "" {
		q = postSelectSQL + ` WHERE p.post_type = 'page' AND p.status = 'published' AND (p.parent_id IS NULL OR p.parent_id = '')`
	} else {
		q = postSelectSQL + ` WHERE p.post_type = 'page' AND p.status = 'published' AND p.parent_id = ?`
		args = append(args, parentID)
	}
	return s.listNavigationPages(q, locale, order, 200, args)
}

// ListPublishedPages returns published pages for the requested language.
func (s *PostService) ListPublishedPages(locale, order string) ([]*Post, error) {
	return s.listNavigationPages(postSelectSQL+` WHERE p.post_type = 'page' AND p.status = 'published'`, locale, order, 1000, nil)
}

func (s *PostService) listNavigationPages(q, locale, order string, limit int, args []any) (_ []*Post, err error) {
	if locale == "" {
		locale, err = s.db.SiteLocale(context.Background())
		if err != nil {
			return nil, err
		}
	}
	q += ` AND p.locale = ?` + pageOrderBySQL(order) + ` LIMIT ?`
	rows, err := s.db.Query(q, append(args, locale, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var pages []*Post
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		pages = append(pages, p)
	}
	return pages, rows.Err()
}

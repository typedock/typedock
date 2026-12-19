package content

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

type Menu struct {
	ID        string
	Name      string
	Location  string
	Locale    string
	CreatedAt string
	UpdatedAt string
	Items     []*MenuItem
}

type MenuItem struct {
	ID         string
	MenuID     string
	ParentID   string
	Label      string
	URL        string
	TargetType string
	TargetID   string
	CSSClass   string
	Icon       string
	SortOrder  int
	Children   []*MenuItem
}

type MenuService struct {
	db   *db.DB
	site *SiteService
}

func NewMenuService(database *db.DB, site *SiteService) *MenuService {
	return &MenuService{db: database, site: site}
}

func (s *MenuService) List() ([]*Menu, error) {
	return s.ListInLocale("")
}

func (s *MenuService) ListInLocale(locale string) ([]*Menu, error) {
	query := `SELECT id, name, location, locale, created_at, updated_at FROM menus`
	var args []any
	if locale != "" {
		query += ` WHERE locale = ?`
		args = append(args, locale)
	}
	rows, err := s.db.Query(query+` ORDER BY name ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Menu
	for rows.Next() {
		var m Menu
		if err := rows.Scan(&m.ID, &m.Name, &m.Location, &m.Locale, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (s *MenuService) GetByID(id string) (*Menu, error) {
	var m Menu
	err := s.db.QueryRow(`SELECT id, name, location, locale, created_at, updated_at FROM menus WHERE id = ? LIMIT 1`, id).
		Scan(&m.ID, &m.Name, &m.Location, &m.Locale, &m.CreatedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := s.ListFlatItems(m.ID)
	if err != nil {
		return nil, err
	}
	m.Items = items
	return &m, nil
}

func (s *MenuService) GetByLocation(location string) (*Menu, error) {
	return s.GetByLocationInLocale("", location)
}

func (s *MenuService) GetByLocationInLocale(locale, location string) (*Menu, error) {
	var m Menu
	query := `SELECT id, name, location, locale, created_at, updated_at FROM menus WHERE location = ?`
	args := []any{location}
	if locale != "" {
		query += ` AND locale = ?`
		args = append(args, locale)
	}
	err := s.db.QueryRow(query+` LIMIT 1`, args...).
		Scan(&m.ID, &m.Name, &m.Location, &m.Locale, &m.CreatedAt, &m.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := s.ResolveTree(m.ID)
	if err != nil {
		return nil, err
	}
	m.Items = items
	return &m, nil
}

func (s *MenuService) Create(name, location string) (*Menu, error) {
	return s.CreateInLocale("", name, location)
}

func (s *MenuService) CreateInLocale(locale, name, location string) (*Menu, error) {
	locale, err := resolveContentLocale(s.db, locale)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	location = strings.TrimSpace(location)
	if name == "" || location == "" {
		return nil, errors.New("menu name and location are required")
	}
	id := core.NewID()
	now := core.NowUTC()
	_, err = s.db.Exec(`INSERT INTO menus (id, name, location, locale, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, id, name, location, locale, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetByID(id)
}

func (s *MenuService) Update(id, name, location string) error {
	_, err := s.db.Exec(`UPDATE menus SET name = ?, location = ?, updated_at = ? WHERE id = ?`, strings.TrimSpace(name), strings.TrimSpace(location), core.NowUTC(), id)
	return err
}

func (s *MenuService) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM menus WHERE id = ?`, id)
	return err
}

func (s *MenuService) ListFlatItems(menuID string) ([]*MenuItem, error) {
	rows, err := s.db.Query(`
		SELECT id, menu_id, parent_id, label, url, target_type, target_id, css_class, icon, sort_order
		FROM menu_items WHERE menu_id = ? ORDER BY sort_order ASC, created_at ASC
	`, menuID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*MenuItem
	for rows.Next() {
		var it MenuItem
		var parentID, u, targetType, targetID, cssClass, icon sql.NullString
		if err := rows.Scan(&it.ID, &it.MenuID, &parentID, &it.Label, &u, &targetType, &targetID, &cssClass, &icon, &it.SortOrder); err != nil {
			return nil, err
		}
		it.ParentID = parentID.String
		it.URL = u.String
		it.TargetType = targetType.String
		it.TargetID = targetID.String
		it.CSSClass = cssClass.String
		it.Icon = icon.String
		out = append(out, &it)
	}
	return out, rows.Err()
}

// ResolveTree loads all items for menuID, batch-resolves target URLs (post/page/category), and nests children.
func (s *MenuService) ResolveTree(menuID string) ([]*MenuItem, error) {
	flat, err := s.ListFlatItems(menuID)
	if err != nil {
		return nil, err
	}
	info := SiteInfo{PostsArchiveSlug: "posts", PostPermalinkMode: PermalinkModeArchive}
	if s.site != nil {
		info = s.site.Info()
	}

	postSlugs, postPrimaryCats, catSlugs := s.preloadMenuTargets(flat, info)

	byID := make(map[string]*MenuItem, len(flat))
	for _, it := range flat {
		it.URL = resolveMenuItemURLFromCache(it, info, postSlugs, postPrimaryCats, catSlugs)
		byID[it.ID] = it
	}

	var roots []*MenuItem
	for _, it := range flat {
		if it.ParentID != "" {
			if p, ok := byID[it.ParentID]; ok {
				p.Children = append(p.Children, it)
				continue
			}
		}
		roots = append(roots, it)
	}
	return roots, nil
}

func (s *MenuService) preloadMenuTargets(flat []*MenuItem, info SiteInfo) (postSlugs, postPrimaryCats, catSlugs map[string]string) {
	postSlugs = map[string]string{}
	postPrimaryCats = map[string]string{}
	catSlugs = map[string]string{}

	postPageSeen := map[string]bool{}
	var postPageIDs []any
	postOnlySeen := map[string]bool{}
	var postOnlyIDs []any
	catSeen := map[string]bool{}
	var catIDs []any

	for _, it := range flat {
		if it.TargetID == "" {
			continue
		}
		switch it.TargetType {
		case "post":
			if !postPageSeen[it.TargetID] {
				postPageSeen[it.TargetID] = true
				postPageIDs = append(postPageIDs, it.TargetID)
			}
			if !postOnlySeen[it.TargetID] {
				postOnlySeen[it.TargetID] = true
				postOnlyIDs = append(postOnlyIDs, it.TargetID)
			}
		case "page":
			if !postPageSeen[it.TargetID] {
				postPageSeen[it.TargetID] = true
				postPageIDs = append(postPageIDs, it.TargetID)
			}
		case "category":
			if !catSeen[it.TargetID] {
				catSeen[it.TargetID] = true
				catIDs = append(catIDs, it.TargetID)
			}
		}
	}

	if len(postPageIDs) > 0 {
		inClause := strings.Repeat("?,", len(postPageIDs)-1) + "?"
		if rows, err := s.db.Query(`SELECT id, slug FROM posts WHERE id IN (`+inClause+`)`, postPageIDs...); err == nil {
			for rows.Next() {
				var id, slug string
				if err := rows.Scan(&id, &slug); err == nil && slug != "" {
					postSlugs[id] = slug
				}
			}
			_ = rows.Close()
		}
	}

	if len(postOnlyIDs) > 0 && NormalizePermalinkMode(info.PostPermalinkMode) == PermalinkModeCategory {
		inClause := strings.Repeat("?,", len(postOnlyIDs)-1) + "?"
		if rows, err := s.db.Query(`
			SELECT pc.post_id, c.slug
			FROM post_categories pc
			JOIN categories c ON c.id = pc.category_id
			WHERE pc.post_id IN (`+inClause+`)
			ORDER BY c.sort_order ASC, c.name ASC
		`, postOnlyIDs...); err == nil {
			for rows.Next() {
				var postID, slug string
				if err := rows.Scan(&postID, &slug); err == nil && slug != "" {
					if _, exists := postPrimaryCats[postID]; !exists {
						postPrimaryCats[postID] = slug
					}
				}
			}
			_ = rows.Close()
		}
	}

	if len(catIDs) > 0 {
		inClause := strings.Repeat("?,", len(catIDs)-1) + "?"
		if rows, err := s.db.Query(`SELECT id, slug FROM categories WHERE id IN (`+inClause+`)`, catIDs...); err == nil {
			for rows.Next() {
				var id, slug string
				if err := rows.Scan(&id, &slug); err == nil && slug != "" {
					catSlugs[id] = slug
				}
			}
			_ = rows.Close()
		}
	}

	return postSlugs, postPrimaryCats, catSlugs
}

func resolveMenuItemURLFromCache(it *MenuItem, info SiteInfo, postSlugs, postPrimaryCats, catSlugs map[string]string) string {
	switch it.TargetType {
	case "post":
		if slug := postSlugs[it.TargetID]; slug != "" {
			p := &Post{PostType: "post", Slug: slug}
			if catSlug := postPrimaryCats[it.TargetID]; catSlug != "" {
				p.Categories = []*Category{{Slug: catSlug}}
			}
			return PostPublicPath(p, info)
		}
	case "page":
		if slug := postSlugs[it.TargetID]; slug != "" {
			return "/" + EncodeSlugPath(slug)
		}
	case "category":
		if slug := catSlugs[it.TargetID]; slug != "" {
			return CategoryPublicPath(slug, info)
		}
	}
	if it.URL == "" {
		return "#"
	}
	return it.URL
}

// ReplaceItems replaces all menu items for menuID atomically.
func (s *MenuService) ReplaceItems(menuID string, items []*MenuItem) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM menu_items WHERE menu_id = ?`, menuID); err != nil {
		return err
	}
	now := core.NowUTC()
	for i, it := range items {
		id := it.ID
		if id == "" {
			id = core.NewID()
		}
		var parent any
		if it.ParentID != "" {
			parent = it.ParentID
		}
		if _, err := tx.Exec(`
			INSERT INTO menu_items (id, menu_id, parent_id, label, url, target_type, target_id, css_class, icon, sort_order, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, id, menuID, parent, it.Label, core.NullIfBlank(it.URL), core.NullIfBlank(it.TargetType), core.NullIfBlank(it.TargetID), core.NullIfBlank(it.CSSClass), core.NullIfBlank(it.Icon), i, now); err != nil {
			return err
		}
	}
	_, _ = tx.Exec(`UPDATE menus SET updated_at = ? WHERE id = ?`, now, menuID)
	return tx.Commit()
}

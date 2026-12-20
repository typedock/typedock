package content

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

type Category struct {
	ID          string
	Slug        string
	Name        string
	Description string
	ParentID    string
	Locale      string
	SortOrder   int
	PostCount   int
	CreatedAt   string
}

type Tag struct {
	ID        string
	Slug      string
	Name      string
	Locale    string
	PostCount int
	CreatedAt string
}

type CategoryService struct {
	db         *db.DB
	generation atomic.Uint64
}

func NewCategoryService(database *db.DB) *CategoryService {
	return &CategoryService{db: database}
}

func (s *CategoryService) notifyChange() {
	if s != nil {
		s.generation.Add(1)
		if s.db != nil {
			s.db.BumpTaxonomyGen()
		}
	}
}

// Generation returns a monotonic counter bumped on category mutations.
func (s *CategoryService) Generation() uint64 {
	if s == nil {
		return 0
	}
	if s.db != nil {
		return s.db.TaxonomyGen()
	}
	return s.generation.Load()
}

func (s *CategoryService) List() ([]*Category, error) {
	return s.ListInLocale("")
}

func (s *CategoryService) ListInLocale(locale string) ([]*Category, error) {
	query := `
		SELECT c.id, c.slug, c.name, c.description, c.parent_id, c.locale, c.sort_order, c.created_at,
		       COUNT(DISTINCT CASE WHEN p.status = 'published' AND p.post_type = 'post' THEN p.id END) AS post_count
		FROM categories c
		LEFT JOIN post_categories pc ON pc.category_id = c.id
		LEFT JOIN posts p ON p.id = pc.post_id`
	var args []any
	if locale != "" {
		query += ` WHERE c.locale = ?`
		args = append(args, locale)
	}
	query += ` GROUP BY c.id
		ORDER BY c.sort_order ASC, c.name ASC
	`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Category
	for rows.Next() {
		var c Category
		var desc, parent sql.NullString
		if err := rows.Scan(&c.ID, &c.Slug, &c.Name, &desc, &parent, &c.Locale, &c.SortOrder, &c.CreatedAt, &c.PostCount); err != nil {
			return nil, err
		}
		c.Description = desc.String
		c.ParentID = parent.String
		out = append(out, &c)
	}
	return out, rows.Err()
}

func (s *CategoryService) GetByID(id string) (*Category, error) {
	var c Category
	var desc, parent sql.NullString
	err := s.db.QueryRow(`
		SELECT id, slug, name, description, parent_id, locale, sort_order, created_at
		FROM categories WHERE id = ? LIMIT 1
	`, id).Scan(&c.ID, &c.Slug, &c.Name, &desc, &parent, &c.Locale, &c.SortOrder, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Description = desc.String
	c.ParentID = parent.String
	return &c, nil
}

func (s *CategoryService) GetBySlug(slug string) (*Category, error) {
	return s.GetBySlugInLocale("", slug)
}

func (s *CategoryService) GetBySlugInLocale(locale, slug string) (*Category, error) {
	var c Category
	var desc, parent sql.NullString
	query := `SELECT id, slug, name, description, parent_id, locale, sort_order, created_at FROM categories WHERE slug = ?`
	args := []any{slug}
	if locale != "" {
		query += ` AND locale = ?`
		args = append(args, locale)
	}
	err := s.db.QueryRow(query+` LIMIT 1`, args...).Scan(&c.ID, &c.Slug, &c.Name, &desc, &parent, &c.Locale, &c.SortOrder, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Description = desc.String
	c.ParentID = parent.String
	return &c, nil
}

func (s *CategoryService) Create(name, slug, description, parentID string, sortOrder int) (*Category, error) {
	return s.CreateInLocale("", name, slug, description, parentID, sortOrder)
}

func (s *CategoryService) CreateInLocale(locale, name, slug, description, parentID string, sortOrder int) (*Category, error) {
	locale, err := resolveContentLocale(s.db, locale)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("category name is required")
	}
	if strings.TrimSpace(slug) == "" {
		slug = Slugify(name, "category")
	} else {
		slug = Slugify(slug, "category")
	}
	if IsReservedRootSlug(slug) {
		return nil, fmt.Errorf("category slug %q is reserved by the system", slug)
	}
	if err := s.checkPublicSlug(slug); err != nil {
		return nil, err
	}
	id := core.NewID()
	now := core.NowUTC()
	var parent any
	if parentID != "" {
		parentCat, err := s.GetByID(parentID)
		if err != nil {
			return nil, err
		}
		if parentCat == nil || parentCat.Locale != locale {
			return nil, errors.New("parent category must have the same language")
		}
		parent = parentID
	}
	_, err = s.db.Exec(`
		INSERT INTO categories (id, slug, name, description, parent_id, locale, sort_order, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, id, slug, name, core.NullIfBlank(description), parent, locale, sortOrder, now)
	if err != nil {
		return nil, err
	}
	s.notifyChange()
	return s.GetByID(id)
}

func (s *CategoryService) Update(id, name, slug, description, parentID string, sortOrder int) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("category name is required")
	}
	if strings.TrimSpace(slug) == "" {
		slug = Slugify(name, "category")
	} else {
		slug = Slugify(slug, "category")
	}
	if IsReservedRootSlug(slug) {
		return fmt.Errorf("category slug %q is reserved by the system", slug)
	}
	if err := s.checkPublicSlug(slug); err != nil {
		return err
	}
	var parent any
	if parentID != "" && parentID != id {
		parent = parentID
	}
	_, err := s.db.Exec(`
		UPDATE categories SET name = ?, slug = ?, description = ?, parent_id = ?, sort_order = ?
		WHERE id = ?
	`, name, slug, core.NullIfBlank(description), parent, sortOrder, id)
	if err == nil {
		s.notifyChange()
	}
	return err
}

func (s *CategoryService) checkPublicSlug(slug string) error {
	if NewSiteService(s.db).Info().PostPermalinkMode == PermalinkModeCategory {
		return s.db.CheckPublicLocalePath(slug)
	}
	return nil
}

func (s *CategoryService) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM categories WHERE id = ?`, id)
	if err == nil {
		s.notifyChange()
	}
	return err
}

type TagService struct {
	db         *db.DB
	generation atomic.Uint64
}

func NewTagService(database *db.DB) *TagService {
	return &TagService{db: database}
}

func (s *TagService) notifyChange() {
	if s != nil {
		s.generation.Add(1)
		if s.db != nil {
			s.db.BumpTaxonomyGen()
		}
	}
}

// Generation returns a monotonic counter bumped on tag mutations.
func (s *TagService) Generation() uint64 {
	if s == nil {
		return 0
	}
	if s.db != nil {
		return s.db.TaxonomyGen()
	}
	return s.generation.Load()
}

func (s *TagService) List() ([]*Tag, error) {
	return s.ListInLocale("")
}

func (s *TagService) ListInLocale(locale string) ([]*Tag, error) {
	query := `
		SELECT t.id, t.slug, t.name, t.locale, t.created_at,
		       COUNT(DISTINCT CASE WHEN p.status = 'published' AND p.post_type = 'post' THEN p.id END) AS post_count
		FROM tags t
		LEFT JOIN post_tags pt ON pt.tag_id = t.id
		LEFT JOIN posts p ON p.id = pt.post_id`
	var args []any
	if locale != "" {
		query += ` WHERE t.locale = ?`
		args = append(args, locale)
	}
	query += ` GROUP BY t.id
		ORDER BY t.name ASC
	`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Tag
	for rows.Next() {
		var t Tag
		if err := rows.Scan(&t.ID, &t.Slug, &t.Name, &t.Locale, &t.CreatedAt, &t.PostCount); err != nil {
			return nil, err
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (s *TagService) GetByID(id string) (*Tag, error) {
	var t Tag
	err := s.db.QueryRow(`SELECT id, slug, name, locale, created_at FROM tags WHERE id = ? LIMIT 1`, id).
		Scan(&t.ID, &t.Slug, &t.Name, &t.Locale, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *TagService) GetBySlug(slug string) (*Tag, error) {
	return s.GetBySlugInLocale("", slug)
}

func (s *TagService) GetBySlugInLocale(locale, slug string) (*Tag, error) {
	var t Tag
	query := `SELECT id, slug, name, locale, created_at FROM tags WHERE slug = ?`
	args := []any{slug}
	if locale != "" {
		query += ` AND locale = ?`
		args = append(args, locale)
	}
	err := s.db.QueryRow(query+` LIMIT 1`, args...).
		Scan(&t.ID, &t.Slug, &t.Name, &t.Locale, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *TagService) Create(name, slug string) (*Tag, error) {
	return s.CreateInLocale("", name, slug)
}

func (s *TagService) CreateInLocale(locale, name, slug string) (*Tag, error) {
	locale, err := resolveContentLocale(s.db, locale)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("tag name is required")
	}
	if strings.TrimSpace(slug) == "" {
		slug = Slugify(name, "tag")
	} else {
		slug = Slugify(slug, "tag")
	}
	id := core.NewID()
	_, err = s.db.Exec(`INSERT INTO tags (id, slug, name, locale, created_at) VALUES (?, ?, ?, ?, ?)`, id, slug, name, locale, core.NowUTC())
	if err != nil {
		return nil, err
	}
	s.notifyChange()
	return s.GetByID(id)
}

// FindOrCreateByName resolves an existing tag by case-insensitive name (ignoring leading '#' / '＃'),
// or creates a new tag with a unique auto-generated slug.
func (s *TagService) FindOrCreateByName(rawName string) (*Tag, error) {
	return s.FindOrCreateByNameInLocale("", rawName)
}

func (s *TagService) FindOrCreateByNameInLocale(locale, rawName string) (*Tag, error) {
	name := strings.TrimSpace(rawName)
	name = strings.TrimSpace(strings.TrimLeft(name, "#＃"))
	if name == "" {
		return nil, nil
	}
	if runes := []rune(name); len(runes) > 100 {
		name = strings.TrimSpace(string(runes[:100]))
		if name == "" {
			return nil, nil
		}
	}

	locale, err := resolveContentLocale(s.db, locale)
	if err != nil {
		return nil, err
	}
	existing, err := s.ListInLocale(locale)
	if err != nil {
		return nil, err
	}
	usedSlugs := make(map[string]bool, len(existing))
	for _, t := range existing {
		usedSlugs[t.Slug] = true
		if strings.EqualFold(strings.TrimSpace(t.Name), name) {
			return t, nil
		}
	}

	baseSlug := Slugify(name, "tag")
	slug := baseSlug
	for i := 2; usedSlugs[slug]; i++ {
		slug = fmt.Sprintf("%s-%d", baseSlug, i)
	}
	created, err := s.CreateInLocale(locale, name, slug)
	if err != nil {
		if existingBySlug, gerr := s.GetBySlugInLocale(locale, slug); gerr == nil && existingBySlug != nil && strings.EqualFold(strings.TrimSpace(existingBySlug.Name), name) {
			return existingBySlug, nil
		}
		return nil, err
	}
	return created, nil
}

func (s *TagService) Update(id, name, slug string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("tag name is required")
	}
	if strings.TrimSpace(slug) == "" {
		slug = Slugify(name, "tag")
	} else {
		slug = Slugify(slug, "tag")
	}
	_, err := s.db.Exec(`UPDATE tags SET name = ?, slug = ? WHERE id = ?`, name, slug, id)
	if err == nil {
		s.notifyChange()
	}
	return err
}

func (s *TagService) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM tags WHERE id = ?`, id)
	if err == nil {
		s.notifyChange()
	}
	return err
}

package content

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/i18n"
)

var ErrInvalidContentLocale = errors.New("invalid or inactive content language")

// TranslationConflict identifies the post already using a requested translation language.
type TranslationConflict struct {
	Field      string
	ExistingID string
	Code       string
}

func (e *TranslationConflict) Error() string {
	return fmt.Sprintf("%s conflicts with post %s", e.Field, e.ExistingID)
}

func resolveContentLocale(d *db.DB, input string) (string, error) {
	ctx := context.Background()
	def, err := d.SiteLocale(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(input) == "" {
		return def, nil
	}
	locale := i18n.Normalize(input)
	if locale == "" || len(locale) > 10 {
		return "", ErrInvalidContentLocale
	}
	if locale == def {
		return locale, nil
	}
	var enabled int
	err = d.QueryRow(`SELECT is_active FROM locales WHERE code = ?`, locale).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && enabled != 1) {
		return "", ErrInvalidContentLocale
	}
	if err != nil {
		return "", err
	}
	return locale, nil
}

func (s *PostService) validateTranslationGroup(groupID, postType string) error {
	var groupType string
	err := s.db.QueryRow(`SELECT post_type FROM translation_groups WHERE id = ?`, groupID).Scan(&groupType)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("translation group does not exist")
	}
	if err != nil {
		return err
	}
	if groupType != postType {
		var existing string
		err := s.db.QueryRow(`SELECT id FROM posts WHERE translation_group_id = ? ORDER BY id LIMIT 1`, groupID).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return &TranslationConflict{Field: "translation_group_id", ExistingID: existing, Code: "translation_group_post_type"}
	}
	return nil
}

// ValidatePostTranslation checks the candidate locale, slug and group without reserving them.
func (s *PostService) ValidatePostTranslation(existing *Post, in PostInput) error {
	groupID := strings.TrimSpace(in.TranslationGroupID)
	var id string
	if existing != nil {
		id = existing.ID
		if groupID == "" {
			groupID = existing.TranslationGroupID
		}
	}
	if groupID != "" {
		if err := s.validateTranslationGroup(groupID, in.PostType); err != nil {
			return err
		}
	}
	slug, _, err := s.postSlug(existing, in, in.PostType, in.Locale, in.Title)
	if err != nil {
		return err
	}
	if !in.StrictSlug || (existing == nil && strings.TrimSpace(in.Slug) == "") {
		slug = ""
	}
	return s.findPostTranslationConflict(id, groupID, in.PostType, in.Locale, slug)
}

func (s *PostService) postSlug(existing *Post, in PostInput, postType, locale, title string) (string, string, error) {
	rawSlug := strings.TrimSpace(in.Slug)
	parentID := strings.TrimSpace(in.ParentID)
	if existing == nil {
		if postType == "page" {
			return s.resolvePageSlugAndParent("", rawSlug, title, parentID, locale)
		}
		if rawSlug == "" {
			rawSlug = title
		}
		return Slugify(rawSlug, postType), "", nil
	}
	if postType == "page" {
		if rawSlug == "" {
			rawSlug = existing.Slug
			if parentID != "" {
				parts := strings.Split(rawSlug, "/")
				rawSlug = parts[len(parts)-1]
			}
		}
		return s.resolvePageSlugAndParent(existing.ID, rawSlug, title, parentID, locale)
	}
	if rawSlug == "" {
		return existing.Slug, "", nil
	}
	return Slugify(rawSlug, existing.Slug), "", nil
}

func (s *PostService) postWriteConflict(err error, id, groupID, postType, locale, slug string) error {
	var conflict *TranslationConflict
	if checkErr := s.findPostTranslationConflict(id, groupID, postType, locale, slug); errors.As(checkErr, &conflict) {
		return conflict
	}
	return err
}

func (s *PostService) findPostTranslationConflict(id, groupID, postType, locale, slug string) error {
	var existing string
	if slug != "" {
		err := s.db.QueryRow(`SELECT id FROM posts WHERE locale = ? AND post_type = ? AND slug = ? AND id <> ?`, locale, postType, slug, id).Scan(&existing)
		if err == nil {
			return &TranslationConflict{Field: "slug", ExistingID: existing, Code: "slug_in_use"}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if groupID == "" {
		return nil
	}
	err := s.db.QueryRow(`SELECT id FROM posts WHERE translation_group_id = ? AND locale = ? AND id <> ?`, groupID, locale, id).Scan(&existing)
	if err == nil {
		return &TranslationConflict{Field: "translation_group_id", ExistingID: existing, Code: "translation_language_in_use"}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (s *PostService) validatePostTermLocales(existing *Post, locale string, categories, tags []string) error {
	for _, terms := range []struct {
		table, links, column, label string
		ids                         []string
	}{
		{"categories", "post_categories", "category_id", "category", categories},
		{"tags", "post_tags", "tag_id", "tag", tags},
	} {
		if terms.ids == nil && existing != nil && existing.Locale != locale {
			query := `SELECT t.id FROM ` + terms.table + ` t JOIN ` + terms.links + ` l ON l.` + terms.column + ` = t.id WHERE l.post_id = ? AND t.locale <> ? LIMIT 1`
			var id string
			err := s.db.QueryRow(query, existing.ID, locale).Scan(&id)
			if err == nil {
				return fmt.Errorf("%s %q must have the same language as the content", terms.label, id)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		for _, id := range terms.ids {
			var otherLocale string
			err := s.db.QueryRow(`SELECT locale FROM `+terms.table+` WHERE id = ? AND locale <> ?`, strings.TrimSpace(id), locale).Scan(&otherLocale)
			if err == nil {
				return fmt.Errorf("%s %q must have the same language as the content", terms.label, id)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	return nil
}

func (s *PostService) checkHomePageLocale(ctx context.Context, id, locale string) error {
	defaultLocale, err := s.db.SiteLocale(ctx)
	if err != nil || locale == defaultLocale {
		return err
	}
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM site_options WHERE key_name = 'site.home_page_id'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var homeID string
	if err := json.Unmarshal([]byte(raw), &homeID); err != nil {
		return err
	}
	if homeID == id {
		return errors.New("select another default-language homepage before changing this page's language")
	}
	return nil
}

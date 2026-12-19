package content

import (
	"context"
	"database/sql"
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

func (s *PostService) postWriteConflict(err error, id, groupID, postType, locale, slug string) error {
	if existing, findErr := s.GetBySlugInLocale(locale, slug, postType, false); findErr == nil && existing != nil && existing.ID != id {
		return &TranslationConflict{Field: "slug", ExistingID: existing.ID, Code: "slug_in_use"}
	}
	var existing string
	if scanErr := s.db.QueryRow(`
		SELECT id FROM posts WHERE translation_group_id = ? AND locale = ? AND id <> ?
	`, groupID, locale, id).Scan(&existing); scanErr == nil {
		return &TranslationConflict{Field: "translation_group_id", ExistingID: existing, Code: "translation_language_in_use"}
	}
	return err
}

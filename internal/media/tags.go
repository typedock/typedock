package media

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/typedock/typedock/internal/core"
)

const TagSourceLocale = "auto_locale"
const TagSourceManual = "manual"

func NormalizeTags(input []string) ([]string, error) {
	if len(input) > 32 {
		return nil, errors.New("provide at most 32 media tags")
	}
	seen := make(map[string]bool, len(input))
	var tags []string
	for _, value := range input {
		tag := strings.ToLower(strings.TrimSpace(value))
		if tag == "" || !utf8.ValidString(tag) || utf8.RuneCountInString(tag) > 100 || strings.ContainsFunc(tag, unicode.IsControl) {
			return nil, errors.New("media tags must contain 1 to 100 characters without control characters")
		}
		if !seen[tag] {
			tags = append(tags, tag)
			seen[tag] = true
		}
	}
	return tags, nil
}

// AddTags adds labels without erasing labels or changing their existing provenance.
func (s *Service) AddTags(ctx context.Context, item *Item, input []string, source string) error {
	tags, err := NormalizeTags(input)
	if err != nil || len(tags) == 0 {
		return err
	}
	values := make([]string, 0, len(tags))
	args := make([]any, 0, 4*len(tags))
	now := core.NowUTC()
	for _, tag := range tags {
		values = append(values, "(?, ?, ?, ?)")
		args = append(args, item.ID, tag, source, now)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO media_tags (media_id, tag, source, created_at) VALUES `+
		strings.Join(values, ", ")+` ON CONFLICT(media_id, tag) DO NOTHING`, args...)
	if err != nil {
		return err
	}
	return s.loadItemTags(item)
}

func (s *Service) loadItemTags(item *Item) (err error) {
	rows, err := s.db.Query(`SELECT tag FROM media_tags WHERE media_id = ? ORDER BY tag LIMIT 256`, item.ID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	item.Tags = nil
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return err
		}
		item.Tags = append(item.Tags, tag)
	}
	return rows.Err()
}

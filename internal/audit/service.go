package audit

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// Entry represents a single audit log row persisted in `change_log`.
type Entry struct {
	ID         string         `json:"id"`
	TargetType string         `json:"target_type"`
	TargetID   string         `json:"target_id"`
	Action     string         `json:"action"`
	Changes    map[string]any `json:"changes,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	UserName   string         `json:"user_name,omitempty"`
	CreatedAt  string         `json:"created_at"`
}

// Filter scopes audit log queries.
type Filter struct {
	TargetType string
	TargetID   string
	Action     string
	UserID     string
	Limit      int
	Offset     int
}

// Service records and queries structured audit entries in `change_log`.
type Service struct {
	db *db.DB
}

func NewService(database *db.DB) *Service {
	return &Service{db: database}
}

// Record appends an immutable audit log entry to `change_log`.
func (s *Service) Record(targetType, targetID, action string, changes map[string]any, actorID, actorName string) error {
	if s == nil || s.db == nil {
		return nil
	}
	targetType = strings.TrimSpace(targetType)
	targetID = strings.TrimSpace(targetID)
	action = strings.TrimSpace(action)
	if targetType == "" || action == "" {
		return nil
	}
	if targetID == "" {
		targetID = "-"
	}
	var changesVal any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("encode audit changes: %w", err)
		}
		changesVal = string(raw)
	}
	_, err := s.db.Exec(`
		INSERT INTO change_log (id, target_type, target_id, action, changes, user_id, user_name, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, core.NewID(), targetType, targetID, action, changesVal, core.NullIfBlank(actorID), core.NullIfBlank(actorName), core.NowUTC())
	return err
}

// List returns matching audit entries ordered newest-first alongside the total count.
func (s *Service) List(f Filter) (entries []*Entry, total int, err error) {
	if s == nil || s.db == nil {
		return []*Entry{}, 0, nil
	}
	var conds []string
	var args []any
	if v := strings.TrimSpace(f.TargetType); v != "" {
		conds = append(conds, "target_type = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.TargetID); v != "" {
		conds = append(conds, "target_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Action); v != "" {
		conds = append(conds, "action = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.UserID); v != "" {
		conds = append(conds, "user_id = ?")
		args = append(args, v)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	if err = s.db.QueryRow(`SELECT COUNT(*) FROM change_log`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.Query(`
		SELECT id, target_type, target_id, action, changes, user_id, user_name, created_at
		FROM change_log`+where+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?
	`, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	entries = make([]*Entry, 0)
	for rows.Next() {
		var e Entry
		var changesRaw, userID, userName sql.NullString
		if err = rows.Scan(&e.ID, &e.TargetType, &e.TargetID, &e.Action, &changesRaw, &userID, &userName, &e.CreatedAt); err != nil {
			return nil, 0, err
		}
		e.UserID = userID.String
		e.UserName = userName.String
		if changesRaw.Valid && strings.TrimSpace(changesRaw.String) != "" {
			var decoded map[string]any
			if uErr := json.Unmarshal([]byte(changesRaw.String), &decoded); uErr == nil {
				e.Changes = decoded
			}
		}
		entries = append(entries, &e)
	}
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

// PruneOlderThan removes audit entries created strictly before cutoff.
func (s *Service) PruneOlderThan(cutoff time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(`DELETE FROM change_log WHERE created_at < ?`, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

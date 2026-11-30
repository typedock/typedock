package component

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// SlotPlacement maps to a row in `slot_placements`.
type SlotPlacement struct {
	ID            string
	SlotName      string
	ComponentType string
	Params        map[string]any
	ParamsJSON    string
	SortOrder     int
	Conditions    SlotConditions
	ConditionsRaw string
	CreatedAt     string
}

// SlotConditions controls when a slot placement renders.
type SlotConditions struct {
	PageTypes    []string `json:"page_types,omitempty"`
	ExcludePaths []string `json:"exclude_paths,omitempty"`
	IncludePaths []string `json:"include_paths,omitempty"`
}

// EvaluateConditions returns true if the placement should be shown for ctx.
func EvaluateConditions(cond SlotConditions, ctx *RenderContext) bool {
	if ctx == nil {
		return true
	}
	if len(cond.PageTypes) > 0 && ctx.PageType != "" {
		if !slices.Contains(cond.PageTypes, "all") && !slices.Contains(cond.PageTypes, ctx.PageType) {
			return false
		}
	}
	if len(cond.ExcludePaths) > 0 && ctx.CurrentPath != "" {
		for _, p := range cond.ExcludePaths {
			if p != "" && (ctx.CurrentPath == p || strings.HasPrefix(ctx.CurrentPath, strings.TrimRight(p, "/")+"/")) {
				return false
			}
		}
	}
	if len(cond.IncludePaths) > 0 && ctx.CurrentPath != "" {
		matched := false
		for _, p := range cond.IncludePaths {
			if p != "" && (ctx.CurrentPath == p || strings.HasPrefix(ctx.CurrentPath, strings.TrimRight(p, "/")+"/")) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

type SlotService struct {
	db *db.DB
}

func NewSlotService(database *db.DB) *SlotService {
	return &SlotService{db: database}
}

func (s *SlotService) GetByID(id string) (*SlotPlacement, error) {
	rows, err := s.db.Query(`
		SELECT id, slot_name, component_type, params, sort_order, conditions, created_at
		FROM slot_placements WHERE id = ? LIMIT 1
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanSlotRows(rows)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return items[0], nil
}

func (s *SlotService) ListAll() ([]*SlotPlacement, error) {
	rows, err := s.db.Query(`
		SELECT id, slot_name, component_type, params, sort_order, conditions, created_at
		FROM slot_placements ORDER BY slot_name ASC, sort_order ASC, created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSlotRows(rows)
}

func (s *SlotService) ListBySlot(slotName string) ([]*SlotPlacement, error) {
	rows, err := s.db.Query(`
		SELECT id, slot_name, component_type, params, sort_order, conditions, created_at
		FROM slot_placements WHERE slot_name = ? ORDER BY sort_order ASC, created_at ASC
	`, slotName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSlotRows(rows)
}

func (s *SlotService) Add(slotName, componentType string, params map[string]any, sortOrder int, cond SlotConditions) (*SlotPlacement, error) {
	id := core.NewID()
	paramsJSON := "{}"
	if len(params) > 0 {
		if b, err := json.Marshal(params); err == nil {
			paramsJSON = string(b)
		}
	}
	var condVal any
	if len(cond.PageTypes) > 0 || len(cond.ExcludePaths) > 0 || len(cond.IncludePaths) > 0 {
		if b, err := json.Marshal(cond); err == nil {
			condVal = string(b)
		}
	}
	_, err := s.db.Exec(`
		INSERT INTO slot_placements (id, slot_name, component_type, params, sort_order, conditions, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, id, slotName, componentType, paramsJSON, sortOrder, condVal, core.NowUTC())
	if err != nil {
		return nil, err
	}
	return &SlotPlacement{
		ID:            id,
		SlotName:      slotName,
		ComponentType: componentType,
		Params:        params,
		ParamsJSON:    paramsJSON,
		SortOrder:     sortOrder,
		Conditions:    cond,
	}, nil
}

func (s *SlotService) Update(id, slotName, componentType string, params map[string]any, sortOrder int) error {
	paramsJSON := "{}"
	if len(params) > 0 {
		if b, err := json.Marshal(params); err == nil {
			paramsJSON = string(b)
		}
	}
	_, err := s.db.Exec(`
		UPDATE slot_placements
		SET slot_name = ?, component_type = ?, params = ?, sort_order = ?
		WHERE id = ?
	`, slotName, componentType, paramsJSON, sortOrder, id)
	return err
}

func (s *SlotService) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM slot_placements WHERE id = ?`, id)
	return err
}

func (s *SlotService) UpdateOrder(id string, sortOrder int) error {
	_, err := s.db.Exec(`UPDATE slot_placements SET sort_order = ? WHERE id = ?`, sortOrder, id)
	return err
}

func (s *SlotService) ClearSlot(slotName string) error {
	_, err := s.db.Exec(`DELETE FROM slot_placements WHERE slot_name = ?`, slotName)
	return err
}

func scanSlotRows(rows *sql.Rows) ([]*SlotPlacement, error) {
	var out []*SlotPlacement
	for rows.Next() {
		var p SlotPlacement
		var paramsRaw, condRaw sql.NullString
		if err := rows.Scan(&p.ID, &p.SlotName, &p.ComponentType, &paramsRaw, &p.SortOrder, &condRaw, &p.CreatedAt); err != nil {
			return nil, err
		}
		p.Params = map[string]any{}
		if paramsRaw.Valid && strings.TrimSpace(paramsRaw.String) != "" {
			p.ParamsJSON = paramsRaw.String
			_ = json.Unmarshal([]byte(paramsRaw.String), &p.Params)
		} else {
			p.ParamsJSON = "{}"
		}
		if condRaw.Valid && strings.TrimSpace(condRaw.String) != "" {
			p.ConditionsRaw = condRaw.String
			_ = json.Unmarshal([]byte(condRaw.String), &p.Conditions)
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

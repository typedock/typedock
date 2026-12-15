package admin

import (
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/theme"
)

type pageTreeEntry struct {
	Post  *content.Post
	Depth int
}

// sortPagesInTreeOrder orders pages hierarchically (parent immediately followed by its children),
// preserving each sibling group's existing order and guarding against cycles.
func sortPagesInTreeOrder(pages []*content.Post) []pageTreeEntry {
	if len(pages) == 0 {
		return nil
	}
	byID := make(map[string]*content.Post, len(pages))
	for _, p := range pages {
		byID[p.ID] = p
	}
	children := make(map[string][]*content.Post, len(pages))
	var roots []*content.Post
	for _, p := range pages {
		if p.ParentID != "" && p.ParentID != p.ID {
			if _, ok := byID[p.ParentID]; ok {
				children[p.ParentID] = append(children[p.ParentID], p)
				continue
			}
		}
		roots = append(roots, p)
	}

	out := make([]pageTreeEntry, 0, len(pages))
	visited := make(map[string]bool, len(pages))
	var walk func(list []*content.Post, depth int)
	walk = func(list []*content.Post, depth int) {
		for _, p := range list {
			if visited[p.ID] {
				continue
			}
			visited[p.ID] = true
			out = append(out, pageTreeEntry{Post: p, Depth: depth})
			if kids := children[p.ID]; len(kids) > 0 {
				walk(kids, depth+1)
			}
		}
	}
	walk(roots, 0)
	// Append any orphaned cyclic nodes defensively.
	for _, p := range pages {
		if !visited[p.ID] {
			out = append(out, pageTreeEntry{Post: p, Depth: 0})
		}
	}
	return out
}

type menuEditorItem struct {
	ID         string
	ParentID   string
	Label      string
	URL        string
	TargetType string
	TargetID   string
	Depth      int
}

// orderMenuItemsForEditor arranges flat menu items into parent-then-children order with a 0/1 depth
// for the Admin menu editor.
func orderMenuItemsForEditor(flat []*content.MenuItem) []menuEditorItem {
	if len(flat) == 0 {
		return nil
	}
	byID := make(map[string]*content.MenuItem, len(flat))
	for _, it := range flat {
		byID[it.ID] = it
	}
	children := make(map[string][]*content.MenuItem)
	var roots []*content.MenuItem
	for _, it := range flat {
		if it.ParentID != "" && it.ParentID != it.ID {
			if _, ok := byID[it.ParentID]; ok {
				children[it.ParentID] = append(children[it.ParentID], it)
				continue
			}
		}
		roots = append(roots, it)
	}

	normalizeType := func(t string) string {
		switch t {
		case "page", "post", "category":
			return t
		default:
			return "url"
		}
	}

	out := make([]menuEditorItem, 0, len(flat))
	visited := make(map[string]bool, len(flat))
	var walk func(list []*content.MenuItem, depth int)
	walk = func(list []*content.MenuItem, depth int) {
		for _, it := range list {
			if visited[it.ID] {
				continue
			}
			visited[it.ID] = true
			d := depth
			if d > 1 {
				d = 1
			}
			out = append(out, menuEditorItem{
				ID:         it.ID,
				ParentID:   it.ParentID,
				Label:      it.Label,
				URL:        it.URL,
				TargetType: normalizeType(it.TargetType),
				TargetID:   it.TargetID,
				Depth:      d,
			})
			if kids := children[it.ID]; len(kids) > 0 {
				walk(kids, d+1)
			}
		}
	}
	walk(roots, 0)
	for _, it := range flat {
		if !visited[it.ID] {
			out = append(out, menuEditorItem{
				ID:         it.ID,
				ParentID:   it.ParentID,
				Label:      it.Label,
				URL:        it.URL,
				TargetType: normalizeType(it.TargetType),
				TargetID:   it.TargetID,
				Depth:      0,
			})
		}
	}
	return out
}

func buildThemeMenuLocations(m *theme.Manifest) []map[string]any {
	if m == nil || len(m.Menus) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m.Menus))
	for k := range m.Menus {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		md := m.Menus[k]
		label := strings.TrimSpace(md.Label)
		if label == "" {
			label = k
		}
		out = append(out, map[string]any{
			"Key":         k,
			"Label":       label,
			"Description": md.Description,
		})
	}
	return out
}

func resolveSubmittedMenuLocation(loc, locSelect, locCustom string) string {
	locSelect = strings.TrimSpace(locSelect)
	locCustom = strings.TrimSpace(locCustom)
	loc = strings.TrimSpace(loc)
	if locSelect != "" {
		if locSelect == "__custom__" {
			if locCustom != "" {
				return locCustom
			}
			return loc
		}
		return locSelect
	}
	if loc != "" {
		return loc
	}
	return locCustom
}

// enrichComponentParamsForSlots returns a copy of a component's ParamSpec slice
// enriched with live admin options (e.g. existing menus for the "menu" component).
func enrichComponentParamsForSlots(c *component.Definition, menus []*content.Menu) []component.ParamSpec {
	if c == nil || len(c.Params) == 0 {
		return []component.ParamSpec{}
	}
	out := make([]component.ParamSpec, len(c.Params))
	for i, p := range c.Params {
		cp := p
		if len(p.Options) > 0 {
			cp.Options = append([]component.ParamOption(nil), p.Options...)
		}
		if c.Type == "menu" && p.Name == "location" && len(menus) > 0 {
			seen := make(map[string]bool, len(menus)+len(p.Options))
			merged := make([]component.ParamOption, 0, len(menus)+len(p.Options))
			for _, m := range menus {
				loc := strings.TrimSpace(m.Location)
				if loc == "" || seen[loc] {
					continue
				}
				seen[loc] = true
				lbl := loc
				if strings.TrimSpace(m.Name) != "" {
					lbl = m.Name + " (" + loc + ")"
				}
				merged = append(merged, component.ParamOption{Value: loc, Label: lbl})
			}
			for _, opt := range p.Options {
				if seen[opt.Value] {
					continue
				}
				seen[opt.Value] = true
				merged = append(merged, opt)
			}
			cp.Options = merged
		}
		out[i] = cp
	}
	return out
}

// isUniqueConstraintError detects duplicate/unique key errors across SQLite, MySQL, and PostgreSQL.
func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate")
}

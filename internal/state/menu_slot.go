package state

import (
	"fmt"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
)

type normMenuItem struct {
	Label    string         `json:"label"`
	Page     string         `json:"page,omitempty"`
	Post     string         `json:"post,omitempty"`
	Category string         `json:"category,omitempty"`
	URL      string         `json:"url,omitempty"`
	CSSClass string         `json:"css_class,omitempty"`
	Icon     string         `json:"icon,omitempty"`
	Children []normMenuItem `json:"children,omitempty"`

	// Preserved internal target identity for untouched existing items (ignored in JSON/diff comparisons).
	existingTargetType string `json:"-"`
	existingTargetID   string `json:"-"`
}

type normPlacement struct {
	Component  string                   `json:"component"`
	Params     map[string]any           `json:"params"`
	Conditions component.SlotConditions `json:"conditions"`
}

func (e *Engine) reconcileMenus(
	specs map[string]MenuSpec,
	dryRun bool,
	plannedCats map[string]string,
	plannedPages map[string]string,
	plannedPosts map[string]string,
	res *Result,
) {
	if e.Menus == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: "*", Error: "menu service unavailable"})
		return
	}
	existingMenus, err := e.Menus.ListInLocale(e.Site.Info().Language)
	if err != nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: "*", Error: err.Error()})
		return
	}
	byLocation := map[string]*content.Menu{}
	for _, m := range existingMenus {
		byLocation[m.Location] = m
	}

	pageSlugByID, postSlugByID, catSlugByID := e.buildMenuTargetMaps(plannedCats, plannedPages, plannedPosts)

	locations := make([]string, 0, len(specs))
	for loc := range specs {
		locations = append(locations, loc)
	}
	sort.Strings(locations)

	for _, loc := range locations {
		spec := specs[loc]
		wantName := strings.TrimSpace(spec.Name)
		if wantName == "" && loc != "" {
			wantName = strings.ToUpper(loc[:1]) + loc[1:]
		}

		wantNorm, err := normalizeMenuSpecs(spec.Items, plannedCats, plannedPages, plannedPosts)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
			continue
		}

		existing := byLocation[loc]
		if existing == nil {
			flatItems := flattenMenuTree(wantNorm, "", plannedCats, plannedPages, plannedPosts)
			if !dryRun {
				created, err := e.Menus.Create(wantName, loc)
				if err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
					continue
				}
				if len(flatItems) > 0 {
					if err := e.Menus.ReplaceItems(created.ID, flatItems); err != nil {
						res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
						continue
					}
				}
			}
			rec := ChangeRecord{
				Action:   ActionCreate,
				Resource: "menu",
				Key:      loc,
				Diff:     map[string]any{"name": wantName, "items": len(flatItems)},
			}
			res.add(rec)
			e.recordAudit(dryRun, rec)
			continue
		}

		curFlat, err := e.Menus.ListFlatItems(existing.ID)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
			continue
		}
		curNorm := buildNormMenuTree(curFlat, pageSlugByID, postSlugByID, catSlugByID)

		finalNorm := curNorm
		shouldSyncItems := len(spec.Items) > 0 || spec.Prune
		if shouldSyncItems {
			if spec.Prune {
				finalNorm = wantNorm
			} else {
				finalNorm = mergeMenuTrees(curNorm, wantNorm)
			}
		}

		diff := map[string]any{}
		nameChanged := spec.Name != "" && existing.Name != wantName
		if nameChanged {
			diff["name"] = map[string]any{"from": existing.Name, "to": wantName}
		}
		itemsChanged := shouldSyncItems && !canonicalEqual(curNorm, finalNorm)
		if itemsChanged {
			diff["items"] = map[string]any{
				"from_count": countMenuTreeItems(curNorm),
				"to_count":   countMenuTreeItems(finalNorm),
			}
		}

		if len(diff) == 0 {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "menu", Key: loc})
			continue
		}
		if !dryRun {
			if nameChanged {
				if err := e.Menus.Update(existing.ID, wantName, loc); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
					continue
				}
			}
			if itemsChanged {
				flatItems := flattenMenuTree(finalNorm, "", plannedCats, plannedPages, plannedPosts)
				if err := e.Menus.ReplaceItems(existing.ID, flatItems); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "menu", Key: loc, Error: err.Error()})
					continue
				}
			}
		}
		rec := ChangeRecord{Action: ActionUpdate, Resource: "menu", Key: loc, Diff: diff}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}
}

func (e *Engine) buildMenuTargetMaps(
	plannedCats map[string]string,
	plannedPages map[string]string,
	plannedPosts map[string]string,
) (pageSlugByID, postSlugByID, catSlugByID map[string]string) {
	pageSlugByID = map[string]string{}
	postSlugByID = map[string]string{}
	catSlugByID = map[string]string{}

	if e.Posts != nil {
		if pages, err := e.Posts.ListAll(content.PostFilter{Locale: e.Site.Info().Language, PostType: "page"}); err == nil {
			for _, p := range pages {
				pageSlugByID[p.ID] = p.Slug
				if _, ok := plannedPages[p.Slug]; !ok {
					plannedPages[p.Slug] = p.ID
				}
			}
		}
		if posts, err := e.Posts.ListAll(content.PostFilter{Locale: e.Site.Info().Language, PostType: "post"}); err == nil {
			for _, p := range posts {
				postSlugByID[p.ID] = p.Slug
				if _, ok := plannedPosts[p.Slug]; !ok {
					plannedPosts[p.Slug] = p.ID
				}
			}
		}
	}
	if e.Categories != nil {
		if cats, err := e.Categories.ListInLocale(e.Site.Info().Language); err == nil {
			for _, c := range cats {
				catSlugByID[c.ID] = c.Slug
				if _, ok := plannedCats[c.Slug]; !ok {
					plannedCats[c.Slug] = c.ID
				}
			}
		}
	}
	return pageSlugByID, postSlugByID, catSlugByID
}

func normalizeMenuSpecs(
	items []MenuItemSpec,
	plannedCats map[string]string,
	plannedPages map[string]string,
	plannedPosts map[string]string,
) ([]normMenuItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]normMenuItem, 0, len(items))
	for _, it := range items {
		label := strings.TrimSpace(it.Label)
		if label == "" {
			return nil, fmt.Errorf("menu item label is required")
		}
		pageSlug := strings.Trim(strings.TrimSpace(it.Page), "/")
		postSlug := strings.Trim(strings.TrimSpace(it.Post), "/")
		catSlug := strings.TrimSpace(it.Category)
		if catSlug != "" {
			catSlug = content.Slugify(catSlug, catSlug)
		}
		urlVal := strings.TrimSpace(it.URL)

		targetCount := 0
		if pageSlug != "" {
			targetCount++
		}
		if postSlug != "" {
			targetCount++
		}
		if catSlug != "" {
			targetCount++
		}
		if targetCount > 1 {
			return nil, fmt.Errorf("menu item %q must specify at most one of page, post, or category", label)
		}

		nm := normMenuItem{
			Label:    label,
			CSSClass: strings.TrimSpace(it.CSSClass),
			Icon:     strings.TrimSpace(it.Icon),
		}
		switch {
		case pageSlug != "":
			if _, ok := plannedPages[pageSlug]; !ok {
				return nil, fmt.Errorf("menu item %q references unknown page slug %q", label, pageSlug)
			}
			nm.Page = pageSlug
		case postSlug != "":
			if _, ok := plannedPosts[postSlug]; !ok {
				return nil, fmt.Errorf("menu item %q references unknown post slug %q", label, postSlug)
			}
			nm.Post = postSlug
		case catSlug != "":
			if _, ok := plannedCats[catSlug]; !ok {
				return nil, fmt.Errorf("menu item %q references unknown category slug %q", label, catSlug)
			}
			nm.Category = catSlug
		default:
			nm.URL = urlVal
		}
		if len(it.Children) > 0 {
			ch, err := normalizeMenuSpecs(it.Children, plannedCats, plannedPages, plannedPosts)
			if err != nil {
				return nil, err
			}
			nm.Children = ch
		}
		out = append(out, nm)
	}
	return out, nil
}

func buildNormMenuTree(
	flat []*content.MenuItem,
	pageSlugByID map[string]string,
	postSlugByID map[string]string,
	catSlugByID map[string]string,
) []normMenuItem {
	if len(flat) == 0 {
		return nil
	}
	byID := make(map[string]*content.MenuItem, len(flat))
	for _, it := range flat {
		byID[it.ID] = it
	}
	childrenByParent := map[string][]*content.MenuItem{}
	var roots []*content.MenuItem
	for _, it := range flat {
		if it.ParentID != "" {
			if _, ok := byID[it.ParentID]; ok {
				childrenByParent[it.ParentID] = append(childrenByParent[it.ParentID], it)
				continue
			}
		}
		roots = append(roots, it)
	}
	var walk func(items []*content.MenuItem) []normMenuItem
	walk = func(items []*content.MenuItem) []normMenuItem {
		out := make([]normMenuItem, 0, len(items))
		for _, it := range items {
			nm := normMenuItem{
				Label:              it.Label,
				CSSClass:           it.CSSClass,
				Icon:               it.Icon,
				existingTargetType: it.TargetType,
				existingTargetID:   it.TargetID,
			}
			switch it.TargetType {
			case "page":
				if slug := pageSlugByID[it.TargetID]; slug != "" {
					nm.Page = slug
				} else {
					nm.URL = it.URL
				}
			case "post":
				if slug := postSlugByID[it.TargetID]; slug != "" {
					nm.Post = slug
				} else {
					nm.URL = it.URL
				}
			case "category":
				if slug := catSlugByID[it.TargetID]; slug != "" {
					nm.Category = slug
				} else {
					nm.URL = it.URL
				}
			default:
				nm.URL = it.URL
			}
			if ch := childrenByParent[it.ID]; len(ch) > 0 {
				nm.Children = walk(ch)
			}
			out = append(out, nm)
		}
		return out
	}
	return walk(roots)
}

func menuItemTargetKey(it normMenuItem) string {
	switch {
	case it.Page != "":
		return "page:" + it.Page
	case it.Post != "":
		return "post:" + it.Post
	case it.Category != "":
		return "category:" + it.Category
	case it.URL != "":
		return "url:" + it.URL
	default:
		return ""
	}
}

func findMatchingMenuItem(cur []normMenuItem, used []bool, want normMenuItem) int {
	for i, c := range cur {
		if !used[i] && canonicalEqual(c, want) {
			return i
		}
	}
	wantKey := menuItemTargetKey(want)
	if wantKey != "" {
		for i, c := range cur {
			if !used[i] && menuItemTargetKey(c) == wantKey {
				return i
			}
		}
	}
	for i, c := range cur {
		if !used[i] && c.Label == want.Label {
			return i
		}
	}
	return -1
}

// mergeMenuTrees preserves unspecified existing menu items and children when prune is false.
func mergeMenuTrees(cur, want []normMenuItem) []normMenuItem {
	used := make([]bool, len(cur))
	out := make([]normMenuItem, 0, len(cur)+len(want))
	for _, w := range want {
		idx := findMatchingMenuItem(cur, used, w)
		if idx >= 0 {
			used[idx] = true
			if len(cur[idx].Children) > 0 {
				w.Children = mergeMenuTrees(cur[idx].Children, w.Children)
			}
		}
		out = append(out, w)
	}
	for i, c := range cur {
		if !used[i] {
			out = append(out, c)
		}
	}
	return out
}

func flattenMenuTree(
	items []normMenuItem,
	parentID string,
	plannedCats map[string]string,
	plannedPages map[string]string,
	plannedPosts map[string]string,
) []*content.MenuItem {
	var out []*content.MenuItem
	for _, it := range items {
		id := core.NewID()
		mi := &content.MenuItem{
			ID:       id,
			ParentID: parentID,
			Label:    it.Label,
			CSSClass: it.CSSClass,
			Icon:     it.Icon,
		}
		switch {
		case it.Page != "":
			mi.TargetType = "page"
			mi.TargetID = plannedPages[it.Page]
		case it.Post != "":
			mi.TargetType = "post"
			mi.TargetID = plannedPosts[it.Post]
		case it.Category != "":
			mi.TargetType = "category"
			mi.TargetID = plannedCats[it.Category]
		case it.existingTargetType != "" && it.existingTargetType != "custom" && it.existingTargetID != "":
			mi.TargetType = it.existingTargetType
			mi.TargetID = it.existingTargetID
			mi.URL = it.URL
		default:
			mi.TargetType = "custom"
			mi.URL = it.URL
		}
		out = append(out, mi)
		if len(it.Children) > 0 {
			out = append(out, flattenMenuTree(it.Children, id, plannedCats, plannedPages, plannedPosts)...)
		}
	}
	return out
}

func countMenuTreeItems(items []normMenuItem) int {
	n := 0
	for _, it := range items {
		n++
		n += countMenuTreeItems(it.Children)
	}
	return n
}

func (e *Engine) reconcileSlots(specs map[string]SlotSpec, dryRun bool, res *Result) {
	if e.Slots == nil {
		res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: "*", Error: "slot service unavailable"})
		return
	}
	slotNames := make([]string, 0, len(specs))
	for k := range specs {
		slotNames = append(slotNames, k)
	}
	sort.Strings(slotNames)

	for _, slotName := range slotNames {
		spec := specs[slotName]
		if len(spec.Items) == 0 && !spec.Prune {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "slot", Key: slotName})
			continue
		}
		existing, err := e.Slots.ListBySlot(slotName)
		if err != nil {
			res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: slotName, Error: err.Error()})
			continue
		}
		curNorm := make([]normPlacement, 0, len(existing))
		for _, p := range existing {
			params := p.Params
			if params == nil {
				params = map[string]any{}
			}
			curNorm = append(curNorm, normPlacement{
				Component:  p.ComponentType,
				Params:     params,
				Conditions: p.Conditions,
			})
		}

		wantNorm := make([]normPlacement, 0, len(spec.Items))
		for _, it := range spec.Items {
			params := it.Params
			if params == nil {
				params = map[string]any{}
			}
			var cond component.SlotConditions
			if it.Conditions != nil {
				cond = *it.Conditions
			}
			wantNorm = append(wantNorm, normPlacement{
				Component:  strings.TrimSpace(it.Component),
				Params:     params,
				Conditions: cond,
			})
		}

		finalNorm := wantNorm
		if !spec.Prune {
			finalNorm = mergeSlotPlacements(curNorm, wantNorm)
		}

		if canonicalEqual(curNorm, finalNorm) {
			res.add(ChangeRecord{Action: ActionNoop, Resource: "slot", Key: slotName})
			continue
		}

		if !dryRun {
			if err := e.Slots.ClearSlot(slotName); err != nil {
				res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: slotName, Error: err.Error()})
				continue
			}
			addFailed := false
			for i, item := range finalNorm {
				if _, err := e.Slots.Add(slotName, item.Component, item.Params, i, item.Conditions); err != nil {
					res.add(ChangeRecord{Action: ActionError, Resource: "slot", Key: slotName, Error: err.Error()})
					addFailed = true
					break
				}
			}
			if addFailed {
				continue
			}
		}

		action := ActionUpdate
		if len(curNorm) == 0 && len(finalNorm) > 0 {
			action = ActionCreate
		} else if len(curNorm) > 0 && len(finalNorm) == 0 {
			action = ActionDelete
		}
		rec := ChangeRecord{
			Action:   action,
			Resource: "slot",
			Key:      slotName,
			Diff:     map[string]any{"from_count": len(curNorm), "to_count": len(finalNorm)},
		}
		res.add(rec)
		e.recordAudit(dryRun, rec)
	}
}

func findMatchingSlotPlacement(cur []normPlacement, used []bool, want normPlacement) int {
	for i, c := range cur {
		if !used[i] && canonicalEqual(c, want) {
			return i
		}
	}
	for i, c := range cur {
		if !used[i] && c.Component == want.Component {
			return i
		}
	}
	return -1
}

// mergeSlotPlacements preserves unspecified existing slot placements when prune is false.
func mergeSlotPlacements(cur, want []normPlacement) []normPlacement {
	used := make([]bool, len(cur))
	out := make([]normPlacement, 0, len(cur)+len(want))
	for _, w := range want {
		idx := findMatchingSlotPlacement(cur, used, w)
		if idx >= 0 {
			used[idx] = true
		}
		out = append(out, w)
	}
	for i, c := range cur {
		if !used[i] {
			out = append(out, c)
		}
	}
	return out
}

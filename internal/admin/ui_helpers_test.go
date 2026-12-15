package admin

import (
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
)

func TestSortPagesInTreeOrder(t *testing.T) {
	// Child appears before parent in raw input (e.g. updated more recently).
	pages := []*content.Post{
		{ID: "child-1", Title: "Child Page", ParentID: "parent-1"},
		{ID: "grandchild-1", Title: "Grandchild Page", ParentID: "child-1"},
		{ID: "parent-1", Title: "Parent Page", ParentID: ""},
		{ID: "solo-1", Title: "Standalone Page", ParentID: ""},
	}
	got := sortPagesInTreeOrder(pages)
	if len(got) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(got))
	}
	wantIDs := []string{"parent-1", "child-1", "grandchild-1", "solo-1"}
	wantDepths := []int{0, 1, 2, 0}
	for i := range wantIDs {
		if got[i].Post.ID != wantIDs[i] || got[i].Depth != wantDepths[i] {
			t.Errorf("entry[%d] = (%s, depth=%d), want (%s, depth=%d)", i, got[i].Post.ID, got[i].Depth, wantIDs[i], wantDepths[i])
		}
	}
}

func TestOrderMenuItemsForEditor(t *testing.T) {
	flat := []*content.MenuItem{
		{ID: "m1", Label: "Docs", TargetType: "page", TargetID: "p1"},
		{ID: "m2", Label: "Install", ParentID: "m1", TargetType: "page", TargetID: "p2"},
		{ID: "m3", Label: "Blog", TargetType: "url", URL: "/posts"},
	}
	got := orderMenuItemsForEditor(flat)
	if len(got) != 3 {
		t.Fatalf("expected 3 items, got %d", len(got))
	}
	if got[0].ID != "m1" || got[0].Depth != 0 || got[0].TargetType != "page" {
		t.Errorf("unexpected item[0]: %+v", got[0])
	}
	if got[1].ID != "m2" || got[1].Depth != 1 || got[1].TargetID != "p2" {
		t.Errorf("unexpected item[1]: %+v", got[1])
	}
	if got[2].ID != "m3" || got[2].Depth != 0 || got[2].TargetType != "url" {
		t.Errorf("unexpected item[2]: %+v", got[2])
	}
}

func TestFormatHelpers(t *testing.T) {
	if got := formatBytesHuman(850); got != "850 B" {
		t.Errorf("formatBytesHuman(850) = %q", got)
	}
	if got := formatBytesHuman(100791); got != "98 KB" {
		t.Errorf("formatBytesHuman(100791) = %q", got)
	}
	if got := formatBytesHuman(2 * 1024 * 1024); got != "2.0 MB" {
		t.Errorf("formatBytesHuman(2MB) = %q", got)
	}
	if got := truncateFilenameMiddle("short.png", 26); got != "short.png" {
		t.Errorf("truncateFilenameMiddle short = %q", got)
	}
	trunc := truncateFilenameMiddle("screenshot_2026_12_14_very_long_filename_12345.png", 24)
	if !hasSuffix(trunc, ".png") || len([]rune(trunc)) > 24 {
		t.Errorf("truncateFilenameMiddle long = %q (runes=%d)", trunc, len([]rune(trunc)))
	}
	d, c := splitFormattedTime("2026-12-14 12:36")
	if d != "2026-12-14" || c != "12:36" {
		t.Errorf("splitFormattedTime = (%q, %q)", d, c)
	}
	if got := resolveSubmittedMenuLocation("", "footer", ""); got != "footer" {
		t.Errorf("resolveSubmittedMenuLocation select = %q", got)
	}
	if got := resolveSubmittedMenuLocation("", "__custom__", "sidebar-links"); got != "sidebar-links" {
		t.Errorf("resolveSubmittedMenuLocation custom = %q", got)
	}
}

func TestEnrichComponentParamsForSlots(t *testing.T) {
	def := &component.Definition{
		Type: "menu",
		Params: []component.ParamSpec{
			{
				Name:    "location",
				Type:    "select",
				Default: "header",
				Options: []component.ParamOption{
					{Value: "header", Label: "Header"},
					{Value: "footer", Label: "Footer"},
				},
			},
		},
	}
	menus := []*content.Menu{
		{Name: "Main Header", Location: "header"},
		{Name: "Footer Links", Location: "footer-links"},
	}
	got := enrichComponentParamsForSlots(def, menus)
	if len(got) != 1 || len(got[0].Options) != 3 {
		t.Fatalf("expected 3 merged menu options, got %+v", got)
	}
	if got[0].Options[0].Value != "header" || got[0].Options[0].Label != "Main Header (header)" {
		t.Errorf("unexpected option[0]: %+v", got[0].Options[0])
	}
	if got[0].Options[1].Value != "footer-links" || got[0].Options[1].Label != "Footer Links (footer-links)" {
		t.Errorf("unexpected option[1]: %+v", got[0].Options[1])
	}
	if got[0].Options[2].Value != "footer" {
		t.Errorf("expected default footer option preserved, got %+v", got[0].Options[2])
	}
	// Verify original definition was not mutated.
	if len(def.Params[0].Options) != 2 {
		t.Errorf("original Definition.Params was mutated: %+v", def.Params[0].Options)
	}
}

func hasSuffix(s, suf string) bool {
	return len(s) >= len(suf) && s[len(s)-len(suf):] == suf
}

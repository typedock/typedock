package state_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/state"
)

func mustParseDoc(t *testing.T, raw string) *state.Document {
	t.Helper()
	doc, err := state.ParseDocument([]byte(raw))
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	return doc
}

func TestEnvSecretAllowlistRedactionAndExportMasking(t *testing.T) {
	env := map[string]string{
		"TYPEDOCK_APP_KEY":         "forbidden-runtime-app-key",
		"TYPEDOCK_SECRET_ENDPOINT": "https://user:s3cr3t-pass@hooks.example.com/notify",
		"TYPEDOCK_SECRET_CFG_KEY":  "cfg-super-secret-value",
	}
	eng, workDir := newTestEngine(t, env)

	// 1. Non-allowlisted env var (${env:TYPEDOCK_APP_KEY}) must be rejected in both plugin settings and external_sources.
	badDoc := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"plugins": {
			"backup": {
				"enabled": true,
				"settings": { "endpoint_url": "${env:TYPEDOCK_APP_KEY}" }
			}
		}
	}`)
	if res, err := eng.Apply(badDoc, workDir, true); err == nil || !res.HasErrors {
		t.Fatalf("expected error for non-allowlisted env var TYPEDOCK_APP_KEY, got res=%+v err=%v", res, err)
	}

	// 2. Non-secret-named plugin key and external_source config key resolved via ${env:TYPEDOCK_SECRET_*}
	// must be redacted in dry-run diffs, apply diffs, AND export-state!
	doc := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"plugins": {
			"backup": {
				"enabled": true,
				"settings": { "endpoint_url": "${env:TYPEDOCK_SECRET_ENDPOINT}" }
			}
		},
		"external_sources": {
			"items": [{
				"slug": "feed",
				"name": "Feed",
				"provider": "generic_json",
				"mount_path": "/items",
				"config": {
					"url": "https://api.example.com/feed",
					"custom_header": "${env:TYPEDOCK_SECRET_CFG_KEY}"
				}
			}]
		}
	}`)

	dryRes, err := eng.Apply(doc, workDir, true)
	if err != nil {
		t.Fatalf("dry-run apply: %v (changes=%+v)", err, dryRes.Changes)
	}
	dryJSON, err := json.Marshal(dryRes)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"s3cr3t-pass", "cfg-super-secret-value"} {
		if strings.Contains(string(dryJSON), secret) {
			t.Fatalf("dry-run diff leaked env-resolved secret %q: %s", secret, string(dryJSON))
		}
	}

	if _, err := eng.Apply(doc, workDir, false); err != nil {
		t.Fatalf("real apply: %v", err)
	}

	exported, err := eng.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	exportedJSON, err := json.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"s3cr3t-pass", "cfg-super-secret-value"} {
		if strings.Contains(string(exportedJSON), secret) {
			t.Fatalf("export-state leaked env-resolved secret %q: %s", secret, string(exportedJSON))
		}
	}
	if got := exported.Plugins["backup"].Settings["endpoint_url"]; got != state.RedactedPlaceholder {
		t.Fatalf("expected endpoint_url masked as %q in export, got %v", state.RedactedPlaceholder, got)
	}
	if got := exported.ExternalSources.Items[0].Config["custom_header"]; got != state.RedactedPlaceholder {
		t.Fatalf("expected external_sources.config.custom_header masked as %q in export, got %v", state.RedactedPlaceholder, got)
	}

	// 3. Re-applying exported state with [REDACTED] placeholders must be a no-op and preserve stored secrets.
	rtRes, err := eng.Apply(exported, workDir, true)
	if err != nil {
		t.Fatalf("round-trip dry-run failed: %v", err)
	}
	if rtRes.HasChanges {
		t.Fatalf("expected 0 changes on round-trip of exported masked secrets, got %+v", rtRes.Changes)
	}
}

func TestLoadRelativeMarkdownRejectsSymlinkEscape(t *testing.T) {
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.md")
	if err := os.WriteFile(secretFile, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseDir := t.TempDir()
	linkPath := filepath.Join(baseDir, "escape.md")
	if err := os.Symlink(secretFile, linkPath); err != nil {
		t.Skipf("symlinks unsupported in test environment: %v", err)
	}

	if _, err := state.LoadRelativeMarkdown(baseDir, "escape.md"); err == nil {
		t.Fatal("expected symlink escaping baseDir to be rejected")
	}
}

func TestFailedItemWithPruneTrueDoesNotDeleteExistingPost(t *testing.T) {
	eng, workDir := newTestEngine(t, nil)

	// Create an initial post via declarative state.
	initial := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"posts": {
			"items": [{
				"external_id": "keep-me",
				"slug": "keep-me",
				"title": "Keep Me",
				"status": "published",
				"body_markdown": "Important content"
			}]
		}
	}`)
	if _, err := eng.Apply(initial, workDir, false); err != nil {
		t.Fatalf("initial apply: %v", err)
	}

	// Re-apply with prune=true AND a broken body_markdown_file on the same post.
	broken := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"posts": {
			"prune": true,
			"items": [{
				"external_id": "keep-me",
				"slug": "keep-me",
				"title": "Keep Me",
				"status": "published",
				"body_markdown_file": "./missing-file.md"
			}]
		}
	}`)
	res, err := eng.Apply(broken, workDir, false)
	if err == nil || !res.HasErrors {
		t.Fatalf("expected error for missing body_markdown_file, got res=%+v err=%v", res, err)
	}
	if res.Summary.Deleted != 0 {
		t.Fatalf("expected 0 deletions when collection had errors, got %d (%+v)", res.Summary.Deleted, res.Changes)
	}
	stillThere, err := eng.Posts.GetByExternalID(state.ExternalSourceName, "keep-me")
	if err != nil || stillThere == nil {
		t.Fatalf("existing post was deleted despite collection error! post=%v err=%v", stillThere, err)
	}
}

func TestMenusAndSlotsPreserveUnspecifiedWithoutPrune(t *testing.T) {
	eng, workDir := newTestEngine(t, nil)

	// Seed two menu items and two slot placements.
	seed := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"menus": {
			"header": {
				"name": "Header",
				"items": [
					{ "label": "One", "url": "/one" },
					{ "label": "Two", "url": "/two" }
				]
			}
		},
		"slots": {
			"sidebar": {
				"items": [
					{ "component": "search_form" },
					{ "component": "latest_posts", "params": { "count": 5 } }
				]
			}
		}
	}`)
	if _, err := eng.Apply(seed, workDir, false); err != nil {
		t.Fatalf("seed apply: %v", err)
	}

	// Apply partial doc with prune=false (default): unspecified items MUST be preserved.
	partial := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"menus": {
			"header": {
				"items": [{ "label": "One", "url": "/one" }]
			}
		},
		"slots": {
			"sidebar": {
				"items": [{ "component": "search_form" }]
			}
		}
	}`)
	res, err := eng.Apply(partial, workDir, false)
	if err != nil {
		t.Fatalf("partial apply: %v", err)
	}
	if res.HasChanges {
		t.Fatalf("expected noop when applying existing subset without prune, got %+v", res.Changes)
	}

	headerMenu, err := eng.Menus.GetByLocation("header")
	if err != nil || headerMenu == nil || len(headerMenu.Items) != 2 {
		t.Fatalf("expected 2 menu items preserved without prune, got %+v err=%v", headerMenu, err)
	}
	sidebarSlots, err := eng.Slots.ListBySlot("sidebar")
	if err != nil || len(sidebarSlots) != 2 {
		t.Fatalf("expected 2 slot placements preserved without prune, got %d err=%v", len(sidebarSlots), err)
	}

	// With prune=true, unspecified items MUST be removed.
	pruned := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"menus": {
			"header": {
				"prune": true,
				"items": [{ "label": "One", "url": "/one" }]
			}
		},
		"slots": {
			"sidebar": {
				"prune": true,
				"items": [{ "component": "search_form" }]
			}
		}
	}`)
	if _, err := eng.Apply(pruned, workDir, false); err != nil {
		t.Fatalf("pruned apply: %v", err)
	}
	headerMenu, err = eng.Menus.GetByLocation("header")
	if err != nil || headerMenu == nil || len(headerMenu.Items) != 1 {
		t.Fatalf("expected 1 menu item after prune=true, got %+v err=%v", headerMenu, err)
	}
	sidebarSlots, err = eng.Slots.ListBySlot("sidebar")
	if err != nil || len(sidebarSlots) != 1 {
		t.Fatalf("expected 1 slot placement after prune=true, got %d err=%v", len(sidebarSlots), err)
	}
}

func TestImportedExternalIdentityAndScheduledAtRoundTrip(t *testing.T) {
	eng, workDir := newTestEngine(t, nil)

	// Simulate a WordPress-imported scheduled post.
	created, err := eng.Posts.Create(content.PostInput{
		PostType:       "post",
		Title:          "Imported Scheduled Post",
		Slug:           "imported-scheduled",
		Status:         "scheduled",
		ScheduledAt:    "2099-05-01 12:00:00",
		BodyMarkdown:   "Imported body",
		ExternalSource: "wordpress",
		ExternalID:     "wp-42",
	})
	if err != nil {
		t.Fatalf("create imported post: %v", err)
	}

	// Export and re-apply must NOT duplicate the post and must report 0 changes.
	exported, err := eng.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if exported.Posts == nil || len(exported.Posts.Items) != 1 {
		t.Fatalf("expected 1 exported post, got %+v", exported.Posts)
	}
	if exported.Posts.Items[0].ExternalSource != "wordpress" || exported.Posts.Items[0].ExternalID != "wp-42" {
		t.Fatalf("expected external_source=wordpress external_id=wp-42, got %+v", exported.Posts.Items[0])
	}
	rtRes, err := eng.Apply(exported, workDir, false)
	if err != nil {
		t.Fatalf("round-trip apply: %v", err)
	}
	if rtRes.HasChanges {
		t.Fatalf("expected 0 changes re-applying exported imported post, got %+v", rtRes.Changes)
	}
	allPosts, err := eng.Posts.ListAll(content.PostFilter{PostType: "post"})
	if err != nil || len(allPosts) != 1 {
		t.Fatalf("expected exactly 1 post (no duplicate), got %d err=%v", len(allPosts), err)
	}

	// Title-only update omitting scheduled_at must preserve existing ScheduledAt!
	titleUpdate := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"posts": {
			"items": [{
				"external_source": "wordpress",
				"external_id": "wp-42",
				"title": "Imported Scheduled Post (Renamed)"
			}]
		}
	}`)
	if _, err := eng.Apply(titleUpdate, workDir, false); err != nil {
		t.Fatalf("title update apply: %v", err)
	}
	reloaded, err := eng.Posts.GetByID(created.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("reload post: %v", err)
	}
	if reloaded.Title != "Imported Scheduled Post (Renamed)" {
		t.Fatalf("expected updated title, got %q", reloaded.Title)
	}
	if reloaded.ScheduledAt == "" || reloaded.ScheduledAt != created.ScheduledAt {
		t.Fatalf("expected ScheduledAt preserved, got %q", reloaded.ScheduledAt)
	}
}

func TestNestedMenuWithDynamicTargetsRoundTrips(t *testing.T) {
	eng, workDir := newTestEngine(t, nil)

	cat, err := eng.Categories.Create("Guides", "guides", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	page, err := eng.Posts.Create(content.PostInput{
		PostType:       "page",
		Title:          "Docs",
		Slug:           "docs",
		Status:         "published",
		ExternalSource: state.ExternalSourceName,
		ExternalID:     "docs",
	})
	if err != nil {
		t.Fatal(err)
	}
	post, err := eng.Posts.Create(content.PostInput{
		PostType:       "post",
		Title:          "First Guide",
		Slug:           "first-guide",
		Status:         "published",
		ExternalSource: state.ExternalSourceName,
		ExternalID:     "first-guide",
	})
	if err != nil {
		t.Fatal(err)
	}

	menu, err := eng.Menus.Create("Primary", "header")
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Menus.ReplaceItems(menu.ID, []*content.MenuItem{
		{ID: "m-root", Label: "Docs", TargetType: "page", TargetID: page.ID},
		{ID: "m-cat", ParentID: "m-root", Label: "Guides", TargetType: "category", TargetID: cat.ID},
		{ID: "m-post", ParentID: "m-cat", Label: "First Guide", TargetType: "post", TargetID: post.ID},
	}); err != nil {
		t.Fatal(err)
	}

	exported, err := eng.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	headerSpec := exported.Menus["header"]
	if len(headerSpec.Items) != 1 || len(headerSpec.Items[0].Children) != 1 || len(headerSpec.Items[0].Children[0].Children) != 1 {
		t.Fatalf("expected 3-level nested menu tree in export, got %+v", headerSpec.Items)
	}
	if headerSpec.Items[0].Page != "docs" || headerSpec.Items[0].Children[0].Category != "guides" || headerSpec.Items[0].Children[0].Children[0].Post != "first-guide" {
		t.Fatalf("dynamic menu targets lost in export: %+v", headerSpec.Items)
	}

	// Re-applying exported state must be a no-op AND applying into a fresh menu must recreate hierarchy + targets.
	rtRes, err := eng.Apply(exported, workDir, true)
	if err != nil || rtRes.HasChanges {
		t.Fatalf("expected 0 changes re-applying nested menu export, got res=%+v err=%v", rtRes, err)
	}
	if err := eng.Menus.Delete(menu.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Apply(exported, workDir, false); err != nil {
		t.Fatalf("recreate nested menu via apply: %v", err)
	}
	rebuilt, err := eng.Menus.GetByLocation("header")
	if err != nil || rebuilt == nil || len(rebuilt.Items) != 1 || len(rebuilt.Items[0].Children) != 1 || len(rebuilt.Items[0].Children[0].Children) != 1 {
		t.Fatalf("expected rebuilt 3-level menu tree, got %+v err=%v", rebuilt, err)
	}
	childCat := rebuilt.Items[0].Children[0]
	grandchildPost := childCat.Children[0]
	if childCat.TargetType != "category" || childCat.TargetID != cat.ID {
		t.Fatalf("expected category target preserved, got %+v", childCat)
	}
	if grandchildPost.TargetType != "post" || grandchildPost.TargetID != post.ID {
		t.Fatalf("expected post target preserved, got %+v", grandchildPost)
	}
}

func TestSlugAdoptionReportsUpdateAndAudits(t *testing.T) {
	eng, workDir := newTestEngine(t, nil)

	// Create an existing untagged page (as if created via admin UI).
	if _, err := eng.Posts.Create(content.PostInput{
		PostType: "page",
		Title:    "About",
		Slug:     "about",
		Status:   "published",
	}); err != nil {
		t.Fatal(err)
	}

	var audited []state.ChangeRecord
	eng.OnAudit = func(rec state.ChangeRecord) {
		audited = append(audited, rec)
	}

	adoptDoc := mustParseDoc(t, `{
		"apiVersion": "typedock/v1",
		"pages": {
			"items": [{
				"external_id": "about-ext",
				"slug": "about",
				"title": "About",
				"status": "published"
			}]
		}
	}`)

	// Dry-run must report ActionUpdate (not ActionNoop) with external_ref diff!
	dryRes, err := eng.Apply(adoptDoc, workDir, true)
	if err != nil {
		t.Fatalf("dry-run adopt: %v", err)
	}
	if !dryRes.HasChanges || dryRes.Summary.Updated != 1 {
		t.Fatalf("expected dry-run slug adoption to report 1 update, got %+v", dryRes)
	}
	if len(audited) != 0 {
		t.Fatalf("dry-run must not write audit records, got %d", len(audited))
	}

	// Real apply must report ActionUpdate AND invoke OnAudit!
	applyRes, err := eng.Apply(adoptDoc, workDir, false)
	if err != nil {
		t.Fatalf("apply adopt: %v", err)
	}
	if !applyRes.HasChanges || applyRes.Summary.Updated != 1 {
		t.Fatalf("expected apply slug adoption to report 1 update, got %+v", applyRes)
	}
	if len(audited) != 1 || audited[0].Action != state.ActionUpdate {
		t.Fatalf("expected 1 audit update record for slug adoption, got %+v", audited)
	}

	// Subsequent apply is now a true no-op.
	secondRes, err := eng.Apply(adoptDoc, workDir, true)
	if err != nil || secondRes.HasChanges {
		t.Fatalf("expected noop after adoption, got res=%+v err=%v", secondRes, err)
	}
}

func TestPostServiceListAllDeterministicPagination(t *testing.T) {
	eng, _ := newTestEngine(t, nil)

	const totalPosts = 7
	for i := 0; i < totalPosts; i++ {
		if _, err := eng.Posts.Create(content.PostInput{
			PostType: "post",
			Title:    fmt.Sprintf("Post %d", i),
			Slug:     fmt.Sprintf("post-%d", i),
			Status:   "published",
		}); err != nil {
			t.Fatal(err)
		}
	}

	all, err := eng.Posts.ListAll(content.PostFilter{PostType: "post", Limit: 2})
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if len(all) != totalPosts {
		t.Fatalf("ListAll returned %d posts, want %d", len(all), totalPosts)
	}
	seen := map[string]bool{}
	for _, p := range all {
		if seen[p.ID] {
			t.Fatalf("duplicate post ID %q across pagination pages", p.ID)
		}
		seen[p.ID] = true
	}
}

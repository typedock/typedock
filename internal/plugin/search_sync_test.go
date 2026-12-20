package plugin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func TestSearchProviderIncrementalSync(t *testing.T) {
	mgr, cfg, database := setupPluginTestEnv(t)
	postSvc := content.NewPostService(database)
	mgr.Posts = postSvc
	postSvc.OnLifecycle = mgr.HandlePostLifecycle
	writeJSPlugin(t, cfg.PluginsDir, "search-provider", `{
		"slug": "search-provider",
		"name": "Search Provider",
		"version": "1.0.0",
		"provides": ["search"],
		"entry": "plugin.js"
	}`, `
function boot(ctx) {
	function logCall(payload) {
		var raw = ctx.kv.get("calls");
		var list = raw ? JSON.parse(raw) : [];
		list.push(payload);
		ctx.kv.set("calls", list);
	}
	ctx.registerCapability("search", function(payload) {
		logCall(payload);
		if (payload.action === "search") {
			if (payload.query === "fallback") return { handled: false };
			return {
				handled: true,
				has_more: false,
				items: [{ id: "p-search", type: "post", title: "Provider Hit", url: "/posts/hit", snippet: "hit snippet", categories: [], tags: [] }]
			};
		}
		if (payload.action === "upsert") {
			return { ok: true, count: (payload.documents || []).length };
		}
		if (payload.action === "delete") return { ok: true };
		return { ok: false, error: "unknown action" };
	});
}
`)
	if err := mgr.Enable("search-provider"); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	readCalls := func() []map[string]any {
		t.Helper()
		var raw string
		if err := database.QueryRow(`SELECT v FROM plugin_kv WHERE plugin_slug = 'search-provider' AND k = 'calls'`).Scan(&raw); err != nil {
			t.Fatalf("read calls KV: %v", err)
		}
		var calls []map[string]any
		if err := json.Unmarshal([]byte(raw), &calls); err != nil {
			// ctx.kv auto-encodes JS values, so stored value may be a JSON string.
			var encoded string
			if err2 := json.Unmarshal([]byte(raw), &encoded); err2 == nil {
				if err3 := json.Unmarshal([]byte(encoded), &calls); err3 != nil {
					t.Fatalf("decode calls: %v / %v", err, err3)
				}
			} else {
				t.Fatalf("decode calls: %v", err)
			}
		}
		return calls
	}

	ctx := content.WithPostEventSource(context.Background(), content.PostSourceAdmin)
	body := `{"type":"doc","content":[` +
		`{"type":"paragraph","content":[{"type":"text","text":"Public searchable body."}]},` +
		`{"type":"componentBlock","attrs":{"component":"reader_gate","params":{"scopes":["plan:pro"]}}},` +
		`{"type":"paragraph","content":[{"type":"text","text":"SECRET_BEHIND_GATE"}]}]}`
	post, err := postSvc.CreateContext(ctx, content.PostInput{
		PostType: "post", Status: "published", Title: "Indexed Post", Slug: "indexed", Excerpt: "Short excerpt", Body: body,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	calls := readCalls()
	if len(calls) != 1 || calls[0]["action"] != "upsert" {
		t.Fatalf("expected one deduplicated upsert on publish, got %#v", calls)
	}
	docs, _ := calls[0]["documents"].([]any)
	if len(docs) != 1 {
		t.Fatalf("expected one document, got %#v", calls[0])
	}
	doc, _ := docs[0].(map[string]any)
	if doc["id"] != post.ID || doc["title"] != "Indexed Post" || doc["locale"] != "en" {
		t.Fatalf("unexpected document metadata: %#v", doc)
	}
	publicText, _ := doc["public_text"].(string)
	if !strings.Contains(publicText, "Public searchable body.") || strings.Contains(publicText, "SECRET_BEHIND_GATE") {
		t.Fatalf("public_text must include only public body and never gated content, got %q", publicText)
	}

	// Capability search action remains a 3-action provider contract.
	searchRes, err := mgr.CallCapability("search", map[string]any{"action": "search", "query": "hit"})
	if err != nil {
		t.Fatalf("search capability: %v", err)
	}
	resMap, _ := searchRes.(map[string]any)
	if handled, _ := resMap["handled"].(bool); !handled {
		t.Fatalf("expected handled search response, got %#v", searchRes)
	}

	// Unpublish -> delete action.
	if _, err := postSvc.UpdateContext(ctx, post.ID, content.PostInput{
		Title: "Indexed Post", Status: "draft", Body: post.Body, Excerpt: "Short excerpt",
	}); err != nil {
		t.Fatalf("Update draft: %v", err)
	}
	calls = readCalls()
	last := calls[len(calls)-1]
	if last["action"] != "delete" {
		t.Fatalf("expected delete on unpublish, got %#v", last)
	}
	ids, _ := last["ids"].([]any)
	if len(ids) != 1 || ids[0] != post.ID {
		t.Fatalf("unexpected delete ids: %#v", last)
	}

	// Republish -> upsert again; trash -> delete; permanent delete -> delete.
	if _, err := postSvc.UpdateContext(ctx, post.ID, content.PostInput{
		Title: "Indexed Post", Status: "published", Body: post.Body, Excerpt: "Short excerpt",
	}); err != nil {
		t.Fatalf("Update publish: %v", err)
	}
	calls = readCalls()
	if calls[len(calls)-1]["action"] != "upsert" {
		t.Fatalf("expected upsert on republish, got %#v", calls[len(calls)-1])
	}
	if err := postSvc.TrashContext(ctx, post.ID); err != nil {
		t.Fatalf("Trash: %v", err)
	}
	calls = readCalls()
	if calls[len(calls)-1]["action"] != "delete" {
		t.Fatalf("expected delete on trash, got %#v", calls[len(calls)-1])
	}
	if err := postSvc.DeleteContext(ctx, post.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	calls = readCalls()
	if calls[len(calls)-1]["action"] != "delete" {
		t.Fatalf("expected delete on permanent delete, got %#v", calls[len(calls)-1])
	}
}

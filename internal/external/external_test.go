package external

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestEncryptDecryptCredentialsAESGCM(t *testing.T) {
	key := "base64:super-secret-app-key-32bytes"
	orig := map[string]string{"bearer_token": "ghp_secret123", "api_key": "k_xyz"}

	enc1, err := EncryptCredentials(key, orig)
	if err != nil || !strings.HasPrefix(enc1, "v1:") {
		t.Fatalf("EncryptCredentials: %q %v", enc1, err)
	}
	enc2, _ := EncryptCredentials(key, orig)
	if enc1 == enc2 {
		t.Fatal("expected random AES-GCM nonce to produce distinct ciphertexts")
	}
	if strings.Contains(enc1, "ghp_secret123") {
		t.Fatal("ciphertext must not contain plaintext token")
	}

	dec, err := DecryptCredentials(key, enc1)
	if err != nil || dec["bearer_token"] != "ghp_secret123" || dec["api_key"] != "k_xyz" {
		t.Fatalf("DecryptCredentials mismatch: %v %#v", err, dec)
	}
	if _, err := DecryptCredentials("wrong-key", enc1); err == nil {
		t.Fatal("expected decryption with wrong APP_KEY to fail")
	}
}

func setupExternalTestService(t *testing.T) *Service {
	t.Helper()
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	svc := NewService(database, cfg.AppKey)
	svc.HTTPClient = http.DefaultClient // allow localhost httptest.Server
	return svc
}

func TestExternalSourceProvidersAndCaching(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case r.URL.Path == "/json-feed":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"items":[{"id":"1","slug":"hello-ext","headline":"Hello External","content":"# Markdown Title\n\nBody text."}]}}`))
		case r.URL.Path == "/wp-json/wp/v2/posts":
			_, _ = w.Write([]byte(`[{"id":42,"slug":"wp-post","link":"https://wp.example/wp-post","date_gmt":"2026-01-01T00:00:00","title":{"rendered":"WP Article"},"excerpt":{"rendered":"<p>Summary</p>"},"content":{"rendered":"<p>Full WP HTML</p>"}}]`))
		case strings.HasPrefix(r.URL.Path, "/repos/org/repo/issues"):
			_, _ = w.Write([]byte(`[{"number":7,"title":"Release v1.0","body":"**Awesome** release!","html_url":"https://github.com/org/repo/issues/7","created_at":"2026-02-01T00:00:00Z","user":{"login":"alice"}}]`))
		case strings.HasPrefix(r.URL.Path, "/spaces/sp1/environments/master/entries"):
			_, _ = w.Write([]byte(`{"items":[{"sys":{"id":"cf1","createdAt":"2026-03-01T00:00:00Z"},"fields":{"title":"Contentful Entry","slug":"cf-entry","body":"Hello from Contentful"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := setupExternalTestService(t)

	// 1. Generic JSON with encrypted Bearer token + dot-path + field mapping + caching
	src, err := svc.Create(SourceInput{
		Slug:            "news",
		Name:            "External News",
		Provider:        "generic_json",
		Config:          map[string]string{"endpoint": srv.URL + "/json-feed", "items_path": "data.items"},
		FieldMapping:    map[string]string{"title": "headline", "body": "content"},
		Credentials:     map[string]string{"bearer_token": "secret-tok"},
		CacheTTLSeconds: 60,
	})
	if err != nil || !src.HasCredentials {
		t.Fatalf("Create generic_json source: %v %#v", err, src)
	}

	_, items, err := svc.FetchList("news", 10)
	if err != nil || len(items) != 1 || items[0].Title != "Hello External" || !strings.Contains(items[0].BodyHTML, "<h1>Markdown Title</h1>") {
		t.Fatalf("FetchList generic_json failed: %v %#v", err, items)
	}
	beforeHits := hits.Load()
	// Second call must hit in-memory TTL cache
	_, items2, err := svc.FetchList("news", 10)
	if err != nil || len(items2) != 1 || hits.Load() != beforeHits {
		t.Fatalf("expected cache hit without extra upstream call (before=%d after=%d)", beforeHits, hits.Load())
	}

	// Component rendering
	reg := component.NewRegistry()
	svc.RegisterComponent(reg)
	renderer := component.NewRenderer(reg, nil, nil)
	compHTML, err := renderer.Render("external_source", map[string]any{"slug": "news"}, &component.RenderContext{BasePath: "/sub"})
	if err != nil || !strings.Contains(compHTML, `/sub/sources/news/hello-ext`) || !strings.Contains(compHTML, "Hello External") {
		t.Fatalf("external_source component failed: %v %s", err, compHTML)
	}

	// 2. WordPress REST
	_, err = svc.Create(SourceInput{
		Slug:     "wp",
		Name:     "WP Feed",
		Provider: "wordpress_rest",
		Config:   map[string]string{"base_url": srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, wpItem, err := svc.FetchDetail("wp", "wp-post")
	if err != nil || wpItem == nil || wpItem.Title != "WP Article" || !strings.Contains(wpItem.BodyHTML, "Full WP HTML") {
		t.Fatalf("wordpress_rest detail failed: %v %#v", err, wpItem)
	}

	// 3. GitHub Issues
	_, err = svc.Create(SourceInput{
		Slug:     "changelog",
		Name:     "Changelog",
		Provider: "github_issues",
		Config:   map[string]string{"api_base": srv.URL, "repo": "org/repo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, ghItems, err := svc.FetchList("changelog", 10)
	if err != nil || len(ghItems) != 1 || !strings.Contains(ghItems[0].BodyHTML, "<strong>Awesome</strong>") {
		t.Fatalf("github_issues failed: %v %#v", err, ghItems)
	}

	// 4. Contentful
	_, err = svc.Create(SourceInput{
		Slug:        "cf",
		Name:        "Contentful",
		Provider:    "contentful",
		Config:      map[string]string{"api_base": srv.URL, "space_id": "sp1"},
		Credentials: map[string]string{"access_token": "cf-tok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, cfItems, err := svc.FetchList("cf", 10)
	if err != nil || len(cfItems) != 1 || cfItems[0].Title != "Contentful Entry" {
		t.Fatalf("contentful failed: %v %#v", err, cfItems)
	}
}

package embed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestParseAllowedOrigins(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"empty defaults to wildcard", "", "*", false},
		{"wildcard", "*", "*", false},
		{"single origin", "https://example.com", "https://example.com", false},
		{"trailing slash stripped", "https://example.com/", "https://example.com", false},
		{"comma separated with spaces", "https://app.example.com, https://*.partner.example.com:8443", "https://app.example.com, https://*.partner.example.com:8443", false},
		{"newline separated deduplicated", "https://a.example.com\nhttps://a.example.com\nhttp://localhost:3000", "https://a.example.com, http://localhost:3000", false},
		{"wildcard wins over list", "https://a.example.com, *", "*", false},
		{"self allowed", "'self', https://a.example.com", "'self', https://a.example.com", false},
		{"path rejected", "https://example.com/blog", "", true},
		{"javascript scheme rejected", "javascript:alert(1)", "", true},
		{"semicolon injection rejected", "https://example.com; script-src *", "", true},
		{"missing scheme rejected", "example.com", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAllowedOrigins(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseAllowedOrigins(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFrameAncestorsDirective(t *testing.T) {
	if got := FrameAncestorsDirective("*"); got != "*" {
		t.Fatalf("expected *, got %q", got)
	}
	if got := FrameAncestorsDirective(""); got != "*" {
		t.Fatalf("expected *, got %q", got)
	}
	if got := FrameAncestorsDirective("https://app.example.com, https://*.sub.example.com"); got != "'self' https://app.example.com https://*.sub.example.com" {
		t.Fatalf("unexpected directive: %q", got)
	}
	if got := FrameAncestorsDirective("'self', https://app.example.com"); got != "'self' https://app.example.com" {
		t.Fatalf("should not duplicate 'self': %q", got)
	}
}

func TestSanitizeCustomCSS(t *testing.T) {
	cases := []string{
		`.td-card > .title { color: red; }</style><script>alert(1)</script><!--x-->`,
		// Nested/recombining payloads must not reconstruct </style> or <script> after 1 or 2 passes
		`.td-card > .title { color: red; }</st</style>yle><scr<script>ipt>alert(1)</scr</script>ipt><!---x--->`,
		`.td-card > .title { color: red; }</st</st</style>yle>yle><scr<scr<script>ipt>ipt>alert(1)</scr</scr</script>ipt>ipt>`,
	}
	for _, raw := range cases {
		pass1 := SanitizeCustomCSS(raw)
		pass2 := SanitizeCustomCSS(pass1)
		if pass1 != pass2 {
			t.Fatalf("SanitizeCustomCSS not idempotent: pass1=%q pass2=%q", pass1, pass2)
		}
		for _, forbidden := range []string{"<", "</style", "<script", "</script", "<!--", "-->"} {
			if strings.Contains(strings.ToLower(pass2), forbidden) {
				t.Fatalf("SanitizeCustomCSS failed to neutralize %q in %q -> %q", forbidden, raw, pass2)
			}
		}
		if !strings.Contains(pass2, ".td-card > .title { color: red; }") {
			t.Fatalf("valid CSS rule with child combinator was unexpectedly altered: %q", pass2)
		}
	}
}

func TestLoaderAndServiceCRUD(t *testing.T) {
	embedsDir := filepath.Join("..", "..", "embeds")
	loader := NewLoader(embedsDir)

	list, err := loader.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) < 2 || list[0].Slug != "text-list" || list[1].Slug != "card-grid" {
		t.Fatalf("expected text-list and card-grid first, got %+v", list)
	}
	if _, err := loader.Load("../themes"); err == nil {
		t.Fatalf("expected path traversal slug to fail")
	}

	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "test.db")
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}

	store := cache.NewStore(filepath.Join(tmp, "cache"))
	svc := NewService(database, loader, store)

	// Reserved slug rejected
	if _, err := svc.Create(EmbedInput{Name: "Bad", Slug: "typedock-embed.js", Template: "text-list"}); err == nil {
		t.Fatalf("expected reserved slug to be rejected")
	}

	created, err := svc.Create(EmbedInput{
		Name:            "Top News",
		Slug:            "top-news",
		Template:        "text-list",
		SourceType:      "posts",
		SourceConfig:    SourceConfig{Count: 5},
		InheritThemeCSS: true,
		CacheTTLSeconds: DefaultCacheTTL,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.AllowedOrigins != "*" {
		t.Fatalf("expected default AllowedOrigins *, got %q", created.AllowedOrigins)
	}
	if created.CacheTTLSeconds != 3600 {
		t.Fatalf("expected default CacheTTLSeconds 3600, got %d", created.CacheTTLSeconds)
	}

	// Duplicate slug rejected
	if _, err := svc.Create(EmbedInput{Name: "Dup", Slug: "top-news", Template: "card-grid"}); err == nil {
		t.Fatalf("expected duplicate slug error")
	}

	// Update origins & template
	updated, err := svc.Update(created.ID, EmbedInput{
		Name:            "Top Cards",
		Slug:            "top-news",
		Template:        "card-grid",
		SourceType:      "pages",
		SourceConfig:    SourceConfig{Count: 3},
		AllowedOrigins:  "https://saas.example.com, https://*.app.example.com",
		CacheTTLSeconds: 1800,
		InheritThemeCSS: false,
		Status:          "active",
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Template != "card-grid" || updated.SourceType != "pages" || updated.CacheTTLSeconds != 1800 {
		t.Fatalf("unexpected updated embed: %+v", updated)
	}
	if updated.AllowedOrigins != "https://saas.example.com, https://*.app.example.com" {
		t.Fatalf("unexpected updated origins: %q", updated.AllowedOrigins)
	}

	// Custom template in temp embeds dir
	customDir := filepath.Join(tmp, "embeds", "custom-box")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(customDir, "embed.json"), []byte(`{"name":"Custom Box","source_types":["posts"]}`), 0o644)
	_ = os.WriteFile(filepath.Join(customDir, "template.html"), []byte(`<div>{{ items|length }}</div>`), 0o644)
	customLoader := NewLoader(filepath.Join(tmp, "embeds"))
	cm, err := customLoader.Load("custom-box")
	if err != nil || cm.Name != "Custom Box" || !cm.SupportsSource("posts") || cm.SupportsSource("pages") {
		t.Fatalf("unexpected custom template load: %+v err=%v", cm, err)
	}

	if err := svc.Delete(created.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if gone, _ := svc.GetByID(created.ID); gone != nil {
		t.Fatalf("expected embed to be deleted")
	}
}

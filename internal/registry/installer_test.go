package registry

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/update"
)

func buildPluginZip(t *testing.T, slug, version, jsBody string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		slug + "/plugin.json": `{"slug":"` + slug + `","name":"` + slug + `","version":"` + version + `","entry":"plugin.js"}`,
		slug + "/plugin.js":   jsBody,
	}
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestInstallPluginAndUpgradeFromSignedRegistry(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	priv, pub, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	v1Zip, v1SHA := buildPluginZip(t, "last-updated", "1.0.0", `function boot(ctx) {}`)
	v2Zip, v2SHA := buildPluginZip(t, "last-updated", "1.1.0", `function boot(ctx) {}`)

	now := time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC)
	var (
		mu         sync.RWMutex
		catalogRaw []byte
		sigRaw     []byte
	)
	publishCatalog := func(cat CatalogV2) {
		b, mErr := json.Marshal(cat)
		if mErr != nil {
			t.Fatalf("marshal catalog: %v", mErr)
		}
		sig, sErr := update.SignHybridWithContext(priv, update.RegistryCatalogSignatureContext, b, "gen", "test")
		if sErr != nil {
			t.Fatalf("sign catalog: %v", sErr)
		}
		mu.Lock()
		catalogRaw = b
		sigRaw = []byte(sig)
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		catB := catalogRaw
		sigB := sigRaw
		mu.RUnlock()
		switch r.URL.Path {
		case "/v2/catalog.json":
			if _, wErr := w.Write(catB); wErr != nil {
				t.Errorf("write catalog: %v", wErr)
			}
		case "/v2/catalog.json.sig":
			if _, wErr := w.Write(sigB); wErr != nil {
				t.Errorf("write sig: %v", wErr)
			}
		case "/v2/packages/plugins/last-updated/1.0.0.zip":
			if _, wErr := w.Write(v1Zip); wErr != nil {
				t.Errorf("write v1 zip: %v", wErr)
			}
		case "/v2/packages/plugins/last-updated/1.1.0.zip":
			if _, wErr := w.Write(v2Zip); wErr != nil {
				t.Errorf("write v2 zip: %v", wErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.PluginsDir = filepath.Join(tmp, "plugins")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close db: %v", closeErr)
		}
	})
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	site := content.NewSiteService(database)
	mgr := plugin.NewManager(cfg, database, site, nil, nil, nil, nil, component.NewRegistry(), nil)
	client := &Client{
		BaseURL:           srv.URL + "/v2",
		TrustedKeys:       []string{pub.FormatPublicKey()},
		Site:              site,
		HTTPClient:        srv.Client(),
		Now:               func() time.Time { return now },
		AllowInsecureHTTP: true,
	}

	makeCat := func(gen uint64, releases []CatalogRelease, revoked map[string]RevocationInfo) CatalogV2 {
		return CatalogV2{
			SchemaVersion:    2,
			RegistryID:       "typedock-official",
			Generation:       gen,
			IssuedAt:         now.Add(-time.Hour).Format(time.RFC3339),
			ExpiresAt:        now.Add(24 * time.Hour).Format(time.RFC3339),
			SignatureSubject: "catalog.json",
			Plugins: []CatalogPlugin{
				{
					Slug:          "last-updated",
					DefaultLocale: "en",
					Author:        "TypeDock",
					Translations:  map[string]LocalizedMeta{"en": {Name: "Last Updated", Summary: "Shows updated date"}},
					Releases:      releases,
					Revoked:       revoked,
				},
			},
		}
	}

	rel1 := CatalogRelease{
		Version: "1.0.0", MinTypeDockVersion: ">=0.8.1",
		DownloadPath: "packages/plugins/last-updated/1.0.0.zip", SHA256: v1SHA, Size: int64(len(v1Zip)),
	}
	rel2 := CatalogRelease{
		Version: "1.1.0", MinTypeDockVersion: ">=0.8.1",
		DownloadPath: "packages/plugins/last-updated/1.1.0.zip", SHA256: v2SHA, Size: int64(len(v2Zip)),
	}

	// Gen 1: only v1.0.0 available.
	publishCatalog(makeCat(1, []CatalogRelease{rel1}, nil))

	// ExpectedSHA256 mismatch (simulating catalog change after page render) must fail.
	if _, _, _, err := InstallPlugin(context.Background(), client, mgr, InstallOptions{
		Slug:           "last-updated",
		Version:        "1.0.0",
		ExpectedSHA256: strings.Repeat("a", 64),
		Mode:           plugin.InstallModeNew,
	}); !errors.Is(err, ErrReleaseChanged) {
		t.Fatalf("expected ErrReleaseChanged, got %v", err)
	}

	// Install v1.0.0 cleanly (disabled).
	res, _, _, err := InstallPlugin(context.Background(), client, mgr, InstallOptions{
		Slug:           "last-updated",
		Version:        "1.0.0",
		ExpectedSHA256: v1SHA,
		CreatedBy:      "admin-1",
		Mode:           plugin.InstallModeNew,
	})
	if err != nil {
		t.Fatalf("InstallPlugin v1.0.0: %v", err)
	}
	if res.Manifest.Version != "1.0.0" || mgr.IsEnabled("last-updated") {
		t.Fatalf("unexpected v1 install state: %+v enabled=%v", res, mgr.IsEnabled("last-updated"))
	}

	// Gen 2: v1.1.0 published -> update succeeds while disabled.
	publishCatalog(makeCat(2, []CatalogRelease{rel1, rel2}, nil))
	upd, _, _, err := InstallPlugin(context.Background(), client, mgr, InstallOptions{
		Slug:      "last-updated",
		CreatedBy: "admin-1",
		Mode:      plugin.InstallModeUpdate,
	})
	if err != nil {
		t.Fatalf("InstallPlugin update to v1.1.0: %v", err)
	}
	if upd.Manifest.Version != "1.1.0" {
		t.Fatalf("updated version = %q, want 1.1.0", upd.Manifest.Version)
	}

	// Gen 3: v1.1.0 revoked; explicit install of revoked version fails with ErrReleaseRevoked.
	publishCatalog(makeCat(3, []CatalogRelease{rel1, rel2}, map[string]RevocationInfo{
		"1.1.0": {Reason: "Regression", RecommendedAction: "Upgrade to 1.1.1"},
	}))
	if _, _, _, err := InstallPlugin(context.Background(), client, mgr, InstallOptions{
		Slug:    "last-updated",
		Version: "1.1.0",
		Mode:    plugin.InstallModeNew,
	}); !errors.Is(err, ErrReleaseRevoked) {
		t.Fatalf("expected ErrReleaseRevoked, got %v", err)
	}
}

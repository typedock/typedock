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

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/update"
)

func makeSignedRegistryFixtures(t *testing.T) (priv *update.HybridPrivateKey, pubText string, zipBytes []byte, zipSHA string) {
	t.Helper()
	var pub *update.HybridPublicKey
	var err error
	priv, pub, err = update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"last-updated/plugin.json": `{"slug":"last-updated","name":"Last Updated","version":"1.0.0","entry":"plugin.js"}`,
		"last-updated/plugin.js":   `function boot(ctx) {}`,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	zipBytes = buf.Bytes()
	sum := sha256.Sum256(zipBytes)
	zipSHA = hex.EncodeToString(sum[:])
	return priv, pub.FormatPublicKey(), zipBytes, zipSHA
}

func setupRegistrySite(t *testing.T) *content.SiteService {
	t.Helper()
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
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
	return content.NewSiteService(database)
}

func TestRegistryClientVerificationFreshnessRollbackRevocationAndDownload(t *testing.T) {
	priv, pubText, zipBytes, zipSHA := makeSignedRegistryFixtures(t)
	otherPriv, _, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair other: %v", err)
	}
	site := setupRegistrySite(t)
	now := time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC)

	var (
		mu          sync.RWMutex
		catalogRaw  []byte
		sigRaw      []byte
		zipPayload  = zipBytes
		redirectExt bool
		hits        int
	)
	setCatalog := func(cat CatalogV2, signKey *update.HybridPrivateKey, sigCtx string) {
		b, mErr := json.Marshal(cat)
		if mErr != nil {
			t.Fatalf("marshal catalog: %v", mErr)
		}
		sig, sErr := update.SignHybridWithContext(signKey, sigCtx, b, "gen-"+string(rune('0'+cat.Generation)), "test")
		if sErr != nil {
			t.Fatalf("sign catalog: %v", sErr)
		}
		mu.Lock()
		catalogRaw = b
		sigRaw = []byte(sig)
		mu.Unlock()
	}

	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, wErr := w.Write(zipBytes); wErr != nil {
			t.Errorf("write otherSrv zip: %v", wErr)
		}
	}))
	defer otherSrv.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		catB := catalogRaw
		sigB := sigRaw
		zB := zipPayload
		redir := redirectExt
		mu.Unlock()

		switch r.URL.Path {
		case "/v2/catalog.json":
			w.Header().Set("Content-Type", "application/json")
			if _, wErr := w.Write(catB); wErr != nil {
				t.Errorf("write catalog: %v", wErr)
			}
		case "/v2/catalog.json.sig":
			w.Header().Set("Content-Type", "application/json")
			if _, wErr := w.Write(sigB); wErr != nil {
				t.Errorf("write sig: %v", wErr)
			}
		case "/v2/packages/plugins/last-updated/1.0.0.zip":
			if redir {
				http.Redirect(w, r, otherSrv.URL+"/evil.zip", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			if _, wErr := w.Write(zB); wErr != nil {
				t.Errorf("write zip: %v", wErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	baseCatalog := func(gen uint64) CatalogV2 {
		return CatalogV2{
			SchemaVersion:    2,
			RegistryID:       "typedock-official",
			Generation:       gen,
			IssuedAt:         now.Add(-1 * time.Hour).Format(time.RFC3339),
			ExpiresAt:        now.Add(6 * 24 * time.Hour).Format(time.RFC3339),
			SignatureSubject: "catalog.json",
			Plugins: []CatalogPlugin{
				{
					Slug:          "last-updated",
					DefaultLocale: "en",
					Author:        "TypeDock",
					Tags:          []string{"date", "block"},
					Translations: map[string]LocalizedMeta{
						"en": {Name: "Last Updated", Summary: "Shows post update date."},
						"ja": {Name: "最終更新日", Summary: "記事の最終更新日を表示します。"},
					},
					Disclosures: plugin.Disclosures{PersonalData: "None"},
					Releases: []CatalogRelease{
						{
							Version:            "1.0.0",
							MinTypeDockVersion: ">=0.8.1",
							TestedUpTo:         "0.9.0",
							DownloadPath:       "packages/plugins/last-updated/1.0.0.zip",
							SHA256:             zipSHA,
							Size:               int64(len(zipBytes)),
						},
						{
							Version:            "1.2.0",
							MinTypeDockVersion: ">=0.8.1",
							DownloadPath:       "packages/plugins/last-updated/1.2.0.zip",
							SHA256:             zipSHA,
							Size:               int64(len(zipBytes)),
						},
						{
							Version:            "2.0.0",
							MinTypeDockVersion: ">=2.0.0",
							DownloadPath:       "packages/plugins/last-updated/2.0.0.zip",
							SHA256:             zipSHA,
							Size:               int64(len(zipBytes)),
						},
					},
					Revoked: map[string]RevocationInfo{
						"1.2.0": {Reason: "Security issue", RecommendedAction: "Use 1.0.0"},
					},
				},
			},
		}
	}

	client := &Client{
		BaseURL:           srv.URL + "/v2",
		TrustedKeys:       []string{pubText},
		Site:              site,
		HTTPClient:        srv.Client(),
		CacheTTL:          15 * time.Minute,
		Now:               func() time.Time { return now },
		AllowInsecureHTTP: true,
	}

	// 1. Fail-closed when no trusted keys configured.
	noKeyClient := &Client{
		BaseURL:           srv.URL + "/v2",
		TrustedKeys:       nil,
		Site:              site,
		HTTPClient:        srv.Client(),
		Now:               func() time.Time { return now },
		AllowInsecureHTTP: true,
	}
	if _, err := noKeyClient.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrNoTrustedRegistryKeys) {
		t.Fatalf("expected ErrNoTrustedRegistryKeys, got %v", err)
	}

	// 2. Valid signed catalog gen=2: verify caching, localization, search, version selection (skips revoked 1.2.0 and future 2.0.0).
	setCatalog(baseCatalog(2), priv, update.RegistryCatalogSignatureContext)
	vc, err := client.BrowseCatalog(context.Background())
	if err != nil {
		t.Fatalf("BrowseCatalog: %v", err)
	}
	if vc.Catalog.Generation != 2 {
		t.Fatalf("generation = %d, want 2", vc.Catalog.Generation)
	}
	hitsAfterFirst := hits
	if _, err := client.BrowseCatalog(context.Background()); err != nil {
		t.Fatalf("cached BrowseCatalog: %v", err)
	}
	if hits != hitsAfterFirst {
		t.Fatalf("expected cached BrowseCatalog to avoid HTTP requests; hits before=%d after=%d", hitsAfterFirst, hits)
	}
	jaMatches := vc.Catalog.Search("最終更新", "ja")
	if len(jaMatches) != 1 || jaMatches[0].Localized("ja").Name != "最終更新日" {
		t.Fatalf("unexpected Japanese search/localization result: %+v", jaMatches)
	}
	rel, ok := jaMatches[0].LatestCompatibleRelease("0.9.0")
	if !ok || rel.Version != "1.0.0" {
		t.Fatalf("expected compatible non-revoked release 1.0.0, got (%+v, %v)", rel, ok)
	}

	// 3. Download ZIP: valid passes, cross-host redirect blocked, tampered bytes rejected.
	gotZip, err := client.DownloadReleaseZip(context.Background(), "last-updated", rel)
	if err != nil || !bytes.Equal(gotZip, zipBytes) {
		t.Fatalf("DownloadReleaseZip valid failed: %v", err)
	}
	mu.Lock()
	redirectExt = true
	mu.Unlock()
	if _, err := client.DownloadReleaseZip(context.Background(), "last-updated", rel); err == nil || !strings.Contains(err.Error(), "cross-host") {
		t.Fatalf("expected cross-host redirect error, got %v", err)
	}
	mu.Lock()
	redirectExt = false
	tampered := append([]byte(nil), zipBytes...)
	tampered[0] ^= 0xff
	zipPayload = tampered
	mu.Unlock()
	if _, err := client.DownloadReleaseZip(context.Background(), "last-updated", rel); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
	mu.Lock()
	zipPayload = zipBytes
	mu.Unlock()

	// 4. Tampered catalog bytes rejected.
	mu.Lock()
	catalogRaw = append(catalogRaw, ' ')
	mu.Unlock()
	if _, err := client.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("tampered catalog = %v, want ErrInvalidSignature", err)
	}

	// 5. Wrong key rejected.
	setCatalog(baseCatalog(3), otherPriv, update.RegistryCatalogSignatureContext)
	if _, err := client.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("wrong key = %v, want ErrInvalidSignature", err)
	}

	// 6. Wrong signature context (release context instead of registry context) rejected.
	setCatalog(baseCatalog(3), priv, update.ReleaseSignatureContext)
	if _, err := client.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("wrong context = %v, want ErrInvalidSignature", err)
	}

	// 7. Expired catalog rejected.
	expiredCat := baseCatalog(3)
	expiredCat.ExpiresAt = now.Add(-1 * time.Minute).Format(time.RFC3339)
	setCatalog(expiredCat, priv, update.RegistryCatalogSignatureContext)
	if _, err := client.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrCatalogExpired) {
		t.Fatalf("expired catalog = %v, want ErrCatalogExpired", err)
	}

	// 8. Rollback to older generation (1 < persisted 2) rejected even after new client ("restart").
	restartedClient := &Client{
		BaseURL:           srv.URL + "/v2",
		TrustedKeys:       []string{pubText},
		Site:              site,
		HTTPClient:        srv.Client(),
		Now:               func() time.Time { return now },
		AllowInsecureHTTP: true,
	}
	setCatalog(baseCatalog(1), priv, update.RegistryCatalogSignatureContext)
	if _, err := restartedClient.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrCatalogRollback) {
		t.Fatalf("rollback generation = %v, want ErrCatalogRollback", err)
	}

	// 9. Same generation (2) with different content rejected.
	diffGen2 := baseCatalog(2)
	diffGen2.Plugins[0].Author = "Altered Author"
	setCatalog(diffGen2, priv, update.RegistryCatalogSignatureContext)
	if _, err := restartedClient.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrCatalogRollback) {
		t.Fatalf("same generation different content = %v, want ErrCatalogRollback", err)
	}

	// 10. Advancing to generation 3 succeeds and updates persisted state.
	setCatalog(baseCatalog(3), priv, update.RegistryCatalogSignatureContext)
	vc3, err := restartedClient.FetchLatestCatalog(context.Background())
	if err != nil || vc3.Catalog.Generation != 3 {
		t.Fatalf("expected gen 3 to succeed, got (%+v, %v)", vc3, err)
	}

	// 11. Reversed save order across two separate Clients (gen 12 persisted before gen 11):
	// gen 11 must be rejected via CAS re-check, and a fresh restarted Client retains max generation 12.
	clientA := &Client{
		BaseURL: srv.URL + "/v2", TrustedKeys: []string{pubText}, Site: site,
		HTTPClient: srv.Client(), Now: func() time.Time { return now }, AllowInsecureHTTP: true,
	}
	clientB := &Client{
		BaseURL: srv.URL + "/v2", TrustedKeys: []string{pubText}, Site: site,
		HTTPClient: srv.Client(), Now: func() time.Time { return now }, AllowInsecureHTTP: true,
	}
	setCatalog(baseCatalog(10), priv, update.RegistryCatalogSignatureContext)
	if _, err := clientA.FetchLatestCatalog(context.Background()); err != nil {
		t.Fatalf("gen 10: %v", err)
	}
	setCatalog(baseCatalog(12), priv, update.RegistryCatalogSignatureContext)
	if _, err := clientA.FetchLatestCatalog(context.Background()); err != nil {
		t.Fatalf("gen 12: %v", err)
	}
	setCatalog(baseCatalog(11), priv, update.RegistryCatalogSignatureContext)
	if _, err := clientB.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrCatalogRollback) {
		t.Fatalf("expected gen 11 after gen 12 to fail with ErrCatalogRollback, got %v", err)
	}
	// Fresh restarted Client must still reject gen 11 and reject tampered gen 12 content.
	afterRestart := &Client{
		BaseURL: srv.URL + "/v2", TrustedKeys: []string{pubText}, Site: site,
		HTTPClient: srv.Client(), Now: func() time.Time { return now }, AllowInsecureHTTP: true,
	}
	if _, err := afterRestart.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrCatalogRollback) {
		t.Fatalf("after restart gen 11 must still be rejected, got %v", err)
	}
	diffGen12 := baseCatalog(12)
	diffGen12.Plugins[0].Author = "Different Gen 12 Author"
	setCatalog(diffGen12, priv, update.RegistryCatalogSignatureContext)
	if _, err := afterRestart.FetchLatestCatalog(context.Background()); !errors.Is(err, ErrCatalogRollback) {
		t.Fatalf("after restart different gen 12 content must be rejected, got %v", err)
	}
}

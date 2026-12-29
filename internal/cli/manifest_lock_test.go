package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/registry"
	"github.com/typedock/typedock/internal/update"
)

func TestParseDeclarativeManifestStrictness(t *testing.T) {
	bad := []struct {
		name string
		json string
		want string
	}{
		{"unknown top field", `{"plugins":{"form":"2.0.1"},"themes":{"default":"1.0.0"}}`, "unknown field"},
		{"duplicate key in plugins", `{"plugins":{"form":"2.0.1","form":"2.0.2"}}`, "duplicate JSON key"},
		{"caret range", `{"plugins":{"form":"^2.0.1"}}`, "exact MAJOR.MINOR.PATCH"},
		{"tilde range", `{"plugins":{"form":"~2.0.1"}}`, "exact MAJOR.MINOR.PATCH"},
		{"gte range", `{"plugins":{"form":">=2.0.1"}}`, "exact MAJOR.MINOR.PATCH"},
		{"leading v", `{"plugins":{"form":"v2.0.1"}}`, "exact MAJOR.MINOR.PATCH"},
		{"missing plugins object", `{}`, "plugins"},
		{"invalid slug", `{"plugins":{"Bad!Slug":"1.0.0"}}`, "invalid package slug"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseDeclarativeManifest([]byte(tc.json)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}

	m, err := ParseDeclarativeManifest([]byte(`{"plugins":{"form":"2.0.1","redirect":"2.0.0"}}`))
	if err != nil || len(m.Plugins) != 2 || m.Plugins["form"] != "2.0.1" {
		t.Fatalf("expected valid manifest, got (%+v, %v)", m, err)
	}
}

func TestDeclarativeInstallUpdateLockRevocationConflictAndResume(t *testing.T) {
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.9.0"

	priv, pub, err := update.GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}

	tmpZips := t.TempDir()
	makeZip := func(slug, ver string) ([]byte, string) {
		p := filepath.Join(tmpZips, slug+"-"+ver+".zip")
		writeTestPluginZipFile(t, p, map[string]string{
			slug + "/plugin.json": `{"slug":"` + slug + `","name":"` + slug + `","version":"` + ver + `","entry":"plugin.js"}`,
			slug + "/plugin.js":   `function boot(ctx) {}`,
		})
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			t.Fatalf("read zip: %v", rErr)
		}
		return raw, sha256HexCLI(raw)
	}
	alphaV1, alphaV1SHA := makeZip("alpha", "1.0.0")
	alphaV2, alphaV2SHA := makeZip("alpha", "1.1.0")
	alphaV3, alphaV3SHA := makeZip("alpha", "1.2.0")
	betaV1, betaV1SHA := makeZip("beta", "2.0.0")
	gammaV1, gammaV1SHA := makeZip("gamma", "1.0.0")

	now := timeNowFixed()
	var (
		mu       sync.RWMutex
		catRaw   []byte
		sigRaw   []byte
		failBeta bool
	)
	setCat := func(gen uint64, revokedAlpha map[string]registry.RevocationInfo) {
		cat := registry.CatalogV2{
			SchemaVersion:    2,
			RegistryID:       "typedock-official",
			Generation:       gen,
			IssuedAt:         now.Add(-timeHour()).Format("2006-01-02T15:04:05Z07:00"),
			ExpiresAt:        now.Add(24 * timeHour()).Format("2006-01-02T15:04:05Z07:00"),
			SignatureSubject: "catalog.json",
			Plugins: []registry.CatalogPlugin{
				{
					Slug: "alpha", DefaultLocale: "en", Author: "TypeDock",
					Translations: map[string]registry.LocalizedMeta{"en": {Name: "Alpha", Summary: "Alpha"}},
					Releases: []registry.CatalogRelease{
						{Version: "1.0.0", MinTypeDockVersion: ">=0.8.1", DownloadPath: "packages/plugins/alpha/1.0.0.zip", SHA256: alphaV1SHA, Size: int64(len(alphaV1))},
						{Version: "1.1.0", MinTypeDockVersion: ">=0.8.1", DownloadPath: "packages/plugins/alpha/1.1.0.zip", SHA256: alphaV2SHA, Size: int64(len(alphaV2))},
						{Version: "1.2.0", MinTypeDockVersion: ">=0.8.1", DownloadPath: "packages/plugins/alpha/1.2.0.zip", SHA256: alphaV3SHA, Size: int64(len(alphaV3))},
					},
					Revoked: revokedAlpha,
				},
				{
					Slug: "beta", DefaultLocale: "en", Author: "TypeDock",
					Translations: map[string]registry.LocalizedMeta{"en": {Name: "Beta", Summary: "Beta"}},
					Releases: []registry.CatalogRelease{
						{Version: "2.0.0", MinTypeDockVersion: ">=0.8.1", DownloadPath: "packages/plugins/beta/2.0.0.zip", SHA256: betaV1SHA, Size: int64(len(betaV1))},
					},
				},
				{
					Slug: "gamma", DefaultLocale: "en", Author: "TypeDock",
					Translations: map[string]registry.LocalizedMeta{"en": {Name: "Gamma", Summary: "Gamma"}},
					Releases: []registry.CatalogRelease{
						{Version: "1.0.0", MinTypeDockVersion: ">=0.8.1", DownloadPath: "packages/plugins/gamma/1.0.0.zip", SHA256: gammaV1SHA, Size: int64(len(gammaV1))},
					},
				},
			},
		}
		b, mErr := jsonMarshalCLI(cat)
		if mErr != nil {
			t.Fatalf("marshal cat: %v", mErr)
		}
		s, sErr := update.SignHybridWithContext(priv, update.RegistryCatalogSignatureContext, b, "gen", "2d test")
		if sErr != nil {
			t.Fatalf("sign cat: %v", sErr)
		}
		mu.Lock()
		catRaw = b
		sigRaw = []byte(s)
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		cB := catRaw
		sB := sigRaw
		fB := failBeta
		mu.RUnlock()
		switch r.URL.Path {
		case "/v2/catalog.json":
			if _, wErr := w.Write(cB); wErr != nil {
				t.Errorf("write catalog: %v", wErr)
			}
		case "/v2/catalog.json.sig":
			if _, wErr := w.Write(sB); wErr != nil {
				t.Errorf("write sig: %v", wErr)
			}
		case "/v2/packages/plugins/alpha/1.0.0.zip":
			if _, wErr := w.Write(alphaV1); wErr != nil {
				t.Errorf("write alpha v1: %v", wErr)
			}
		case "/v2/packages/plugins/alpha/1.1.0.zip":
			if _, wErr := w.Write(alphaV2); wErr != nil {
				t.Errorf("write alpha v2: %v", wErr)
			}
		case "/v2/packages/plugins/alpha/1.2.0.zip":
			if _, wErr := w.Write(alphaV3); wErr != nil {
				t.Errorf("write alpha v3: %v", wErr)
			}
		case "/v2/packages/plugins/beta/2.0.0.zip":
			if fB {
				http.Error(w, "temporary outage", http.StatusServiceUnavailable)
				return
			}
			if _, wErr := w.Write(betaV1); wErr != nil {
				t.Errorf("write beta v1: %v", wErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg, database, _ := setupPackagesCLITestEnv(t, false)
	deps := PackagesDeps{
		Config: cfg,
		DB:     database,
		BuildRegistry: func(site *content.SiteService) (*registry.Client, error) {
			return &registry.Client{
				BaseURL:           srv.URL + "/v2",
				TrustedKeys:       []string{pub.FormatPublicKey()},
				Site:              site,
				HTTPClient:        srv.Client(),
				Now:               timeNowFixed,
				AllowInsecureHTTP: true,
			}, nil
		},
	}

	workDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		if chErr := os.Chdir(origWD); chErr != nil {
			t.Errorf("restore wd: %v", chErr)
		}
	})

	setCat(1, nil)
	if err := os.WriteFile(filepath.Join(workDir, "typedock.json"), []byte(`{"plugins":{"beta":"2.0.0","alpha":"1.0.0"}}`), 0o644); err != nil {
		t.Fatalf("write typedock.json: %v", err)
	}

	// 1. Simulate partial failure on beta: alpha succeeds, beta fails, lock is NOT written yet, re-run finishes cleanly.
	mu.Lock()
	failBeta = true
	mu.Unlock()
	var out, errBuf bytes.Buffer
	err = RunPackages([]string{"install"}, deps, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "succeeded=[alpha@1.0.0]") || !strings.Contains(err.Error(), "failed at plugin/beta@2.0.0") {
		t.Fatalf("expected structured partial failure error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "typedock.lock")); !os.IsNotExist(statErr) {
		t.Fatalf("typedock.lock must not be written on partial failure; statErr=%v", statErr)
	}

	// Clear transient failure and re-run install: alpha is skipped, beta installed, typedock.lock written deterministically.
	mu.Lock()
	failBeta = false
	mu.Unlock()
	out.Reset()
	if err := RunPackages([]string{"install"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("resume install failed: %v", err)
	}
	if !strings.Contains(out.String(), "[SKIP   ] plugin/alpha 1.0.0") || !strings.Contains(out.String(), "[INSTALL] plugin/beta 2.0.0") {
		t.Fatalf("unexpected resume output:\n%s", out.String())
	}
	lockRaw, err := os.ReadFile(filepath.Join(workDir, "typedock.lock"))
	if err != nil {
		t.Fatalf("read typedock.lock: %v", err)
	}
	// Verify no host paths or secrets leaked into typedock.lock, and entries are sorted (alpha before beta).
	if strings.Contains(string(lockRaw), workDir) || strings.Index(string(lockRaw), `"alpha"`) > strings.Index(string(lockRaw), `"beta"`) {
		t.Fatalf("unexpected typedock.lock content:\n%s", string(lockRaw))
	}

	// 2. Re-running install is idempotent (skips all).
	out.Reset()
	if err := RunPackages([]string{"install"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("idempotent install failed: %v", err)
	}
	if !strings.Contains(out.String(), "applied=0 skipped=2") {
		t.Fatalf("expected applied=0 skipped=2, got:\n%s", out.String())
	}

	// 3. Edit typedock.json to bump alpha to 1.1.0 (while catalog also has 1.2.0) and drop beta:
	// - `install` must reject lock mismatch.
	// - `update` moves alpha to 1.1.0 (NOT 1.2.0!), does NOT delete beta, and updates typedock.lock.
	if err := os.WriteFile(filepath.Join(workDir, "typedock.json"), []byte(`{"plugins":{"alpha":"1.1.0"}}`), 0o644); err != nil {
		t.Fatalf("update typedock.json: %v", err)
	}
	if err := RunPackages([]string{"install"}, deps, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "packages update") {
		t.Fatalf("expected install to reject manifest/lock drift, got %v", err)
	}
	out.Reset()
	if err := RunPackages([]string{"update"}, deps, &out, &errBuf); err != nil {
		t.Fatalf("declarative update failed: %v", err)
	}
	if !strings.Contains(out.String(), "[UPDATE ] plugin/alpha 1.1.0") {
		t.Fatalf("expected alpha updated to exact 1.1.0 (not 1.2.0), got:\n%s", out.String())
	}
	if _, statErr := os.Stat(filepath.Join(cfg.PluginsDir, "beta", "plugin.json")); statErr != nil {
		t.Fatalf("removing beta from typedock.json must NOT auto-delete beta: %v", statErr)
	}

	// 4. Lock does NOT bypass revocation checks: revoking alpha 1.1.0 causes `install` to fail.
	setCat(2, map[string]registry.RevocationInfo{
		"1.1.0": {Reason: "Revoked in gen 2"},
	})
	if err := RunPackages([]string{"install"}, deps, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("expected revoked version rejected even with matching lock, got %v", err)
	}

	// 5. Manually placed/bundled plugin with same version (and no provenance record) is never silently adopted.
	setCat(3, nil)
	manualDir := filepath.Join(cfg.PluginsDir, "gamma")
	if err := os.MkdirAll(manualDir, 0o755); err != nil {
		t.Fatalf("mkdir gamma: %v", err)
	}
	if err := os.WriteFile(filepath.Join(manualDir, "plugin.json"), []byte(`{"slug":"gamma","name":"gamma","version":"1.0.0","entry":"plugin.js"}`), 0o644); err != nil {
		t.Fatalf("write manual gamma plugin.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(manualDir, "plugin.js"), []byte(`function boot(ctx) {}`), 0o644); err != nil {
		t.Fatalf("write manual gamma plugin.js: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "typedock.json"), []byte(`{"plugins":{"gamma":"1.0.0"}}`), 0o644); err != nil {
		t.Fatalf("write typedock.json gamma: %v", err)
	}
	if err := RunPackages([]string{"update"}, deps, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "not adopted") {
		t.Fatalf("expected conflict refusing to adopt manual gamma plugin, got %v", err)
	}

	// 6. Switching registry_id must reject updating an existing plugin installed from another registry.
	catOtherReg := registry.CatalogV2{
		SchemaVersion:    2,
		RegistryID:       "other-registry",
		Generation:       1,
		IssuedAt:         now.Add(-timeHour()).Format("2006-01-02T15:04:05Z07:00"),
		ExpiresAt:        now.Add(24 * timeHour()).Format("2006-01-02T15:04:05Z07:00"),
		SignatureSubject: "catalog.json",
		Plugins: []registry.CatalogPlugin{
			{
				Slug: "alpha", DefaultLocale: "en", Author: "Other",
				Translations: map[string]registry.LocalizedMeta{"en": {Name: "Alpha", Summary: "Alpha"}},
				Releases: []registry.CatalogRelease{
					{Version: "1.2.0", MinTypeDockVersion: ">=0.8.1", DownloadPath: "packages/plugins/alpha/1.2.0.zip", SHA256: alphaV3SHA, Size: int64(len(alphaV3))},
				},
			},
		},
	}
	bOther, err := jsonMarshalCLI(catOtherReg)
	if err != nil {
		t.Fatalf("marshal other reg: %v", err)
	}
	sOther, err := update.SignHybridWithContext(priv, update.RegistryCatalogSignatureContext, bOther, "gen", "other")
	if err != nil {
		t.Fatalf("sign other reg: %v", err)
	}
	mu.Lock()
	catRaw = bOther
	sigRaw = []byte(sOther)
	mu.Unlock()
	lockBefore, err := os.ReadFile(filepath.Join(workDir, "typedock.lock"))
	if err != nil {
		t.Fatalf("read lock before cross-registry attempt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "typedock.json"), []byte(`{"plugins":{"alpha":"1.2.0"}}`), 0o644); err != nil {
		t.Fatalf("write typedock.json alpha 1.2.0: %v", err)
	}
	if err := RunPackages([]string{"update"}, deps, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "belongs to registry") {
		t.Fatalf("expected declarative cross-registry update rejection, got %v", err)
	}
	lockAfter, err := os.ReadFile(filepath.Join(workDir, "typedock.lock"))
	if err != nil || string(lockAfter) != string(lockBefore) {
		t.Fatalf("typedock.lock must remain unchanged after cross-registry rejection")
	}
}

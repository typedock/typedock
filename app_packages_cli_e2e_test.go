package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/cli"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin/native"
)

func copyDirRecursive(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copyDirRecursive %s -> %s: %v", src, dst, err)
	}
}

func setupIsolatedSiteRoot(t *testing.T) (siteRoot, pluginsDir string) {
	t.Helper()
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	siteRoot = t.TempDir()
	copyDirRecursive(t, filepath.Join(repoRoot, "themes", "default"), filepath.Join(siteRoot, "themes", "default"))
	copyDirRecursive(t, filepath.Join(repoRoot, "public", "admin"), filepath.Join(siteRoot, "public", "admin"))
	pluginsDir = filepath.Join(siteRoot, "custom-plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatalf("mkdir custom-plugins: %v", err)
	}
	return siteRoot, pluginsDir
}

func loginAdminClient(t *testing.T, baseURL, email, password string) (*http.Client, *http.Client) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client := &http.Client{Jar: jar}
	noRedirect := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get(baseURL + "/admin/login")
	if err != nil {
		t.Fatalf("GET /admin/login: %v", err)
	}
	loginBody, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatalf("close login GET body: %v", closeErr)
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/login status=%d err=%v", resp.StatusCode, err)
	}
	csrf := extractCSRF(t, string(loginBody))

	resp, err = client.PostForm(baseURL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {email},
		"password":    {password},
	})
	if err != nil {
		t.Fatalf("POST /admin/login: %v", err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read login POST body: %v", err)
	}
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatalf("close login POST body: %v", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/login status=%d", resp.StatusCode)
	}
	return client, noRedirect
}

func fetchBody(t *testing.T, client *http.Client, targetURL string) (int, http.Header, string) {
	t.Helper()
	resp, err := client.Get(targetURL)
	if err != nil {
		t.Fatalf("GET %s: %v", targetURL, err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close GET %s: read=%v close=%v", targetURL, readErr, closeErr)
	}
	return resp.StatusCode, resp.Header, string(raw)
}

func postFormExpectOK(t *testing.T, client *http.Client, targetURL string, vals url.Values) (int, string) {
	t.Helper()
	resp, err := client.PostForm(targetURL, vals)
	if err != nil {
		t.Fatalf("POST %s: %v", targetURL, err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close POST %s: read=%v close=%v", targetURL, readErr, closeErr)
	}
	return resp.StatusCode, string(raw)
}

func makePackagesE2EConfig(t *testing.T, siteRoot, sharedDir, dbPath, pluginsDir, workSubdir string, stateless bool) *core.Config {
	t.Helper()
	cfg := core.DefaultConfig(siteRoot)
	cfg.DataDir = filepath.Join(sharedDir, "storage")
	cfg.DBSQLitePath = dbPath
	cfg.PluginsDir = pluginsDir
	if stateless {
		cfg.Mode = core.ModeStateless
		cfg.WorkDir = filepath.Join(sharedDir, workSubdir)
		cfg.AppURL = "https://cms.example.com"
		cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
		cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
		cfg.MediaURI = "gs://priv-bucket/site-a/"
		cfg.S3Auth = "gcp-metadata"
		if err := cfg.EnsureWorkDirs(); err != nil {
			t.Fatalf("EnsureWorkDirs: %v", err)
		}
	} else {
		if err := cfg.EnsureDirs(); err != nil {
			t.Fatalf("EnsureDirs: %v", err)
		}
	}
	return cfg
}

func TestCLIPackagesInstallSyntheticGojaE2E(t *testing.T) {
	for _, stateless := range []bool{false, true} {
		modeName := "traditional"
		if stateless {
			modeName = "stateless"
		}
		t.Run(modeName, func(t *testing.T) {
			siteRoot, pluginsDir := setupIsolatedSiteRoot(t)
			sharedDir := t.TempDir()
			dbPath := filepath.Join(sharedDir, "cms.db")
			storage := newFakeStatelessStorage()
			if stateless {
				oldOverride := statelessStorageOverride
				statelessStorageOverride = storage
				t.Cleanup(func() { statelessStorageOverride = oldOverride })
			}

			cfg1 := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "work-1", stateless)
			database, err := db.Open(cfg1)
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			if _, err := database.MigrateWithLock(); err != nil {
				t.Fatalf("MigrateWithLock: %v", err)
			}
			if _, err := database.SeedInitial(db.SeedOptions{
				SiteName:      "CLI Install E2E",
				AdminEmail:    "admin@example.com",
				AdminName:     "Admin",
				AdminPassword: "super-secret-password",
				WithDemo:      false,
			}); err != nil {
				t.Fatalf("SeedInitial: %v", err)
			}

			// Synthetic Goja plugin ZIP with top-level directory and version-only filename.
			zipPath := filepath.Join(t.TempDir(), "1.4.0.zip")
			zipBytes := buildZipBytes(t, map[string][]byte{
				"synth-goja/plugin.json": []byte(`{"slug":"synth-goja","name":"Synth Goja","version":"1.4.0","description":"Synthetic Goja plugin","entry":"plugin.js"}`),
				"synth-goja/plugin.js": []byte(`
function boot(ctx) {
  ctx.registerRoute("GET", "/hello", function(req) {
    var n = parseInt(ctx.kv.get("hits") || "0", 10) + 1;
    ctx.kv.set("hits", String(n));
    return { status: 200, json: { ok: true, hits: n } };
  });
  ctx.addRedirectResolver(function(reqPath) {
    if (reqPath === "/go-old") {
      return { target: "/go-new", status: 301 };
    }
    return null;
  });
}
`),
			})
			if err := os.WriteFile(zipPath, zipBytes, 0o644); err != nil {
				t.Fatalf("write synthetic zip: %v", err)
			}

			var out, errBuf bytes.Buffer
			err = cli.RunPackages([]string{"install", "-file", zipPath}, cli.PackagesDeps{
				Config: cfg1,
				DB:     database,
				EnsureSchema: func() error {
					return ensureSchemaForCLI(cfg1, database)
				},
				BuildStorage: func() (media.KeyedStorageDriver, error) {
					return buildObjectStorage(cfg1)
				},
				RegisterNative: native.RegisterAll,
			}, &out, &errBuf)
			if err != nil {
				t.Fatalf("packages install failed: %v (stderr=%s)", err, errBuf.String())
			}
			wantTarget := "filesystem"
			if stateless {
				wantTarget = "pkgstore"
			}
			wantLine := "Installed plugin synth-goja 1.4.0 (" + wantTarget + ", disabled)\n"
			if out.String() != wantLine {
				t.Fatalf("stdout = %q, want %q", out.String(), wantLine)
			}

			// Start app, verify listed & disabled in /admin/plugins, enable via Admin UI, exercise Goja.
			h1, err := buildAppHandler(cfg1, database, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler 1: %v", err)
			}
			ts1 := httptest.NewServer(h1)
			client, noRedirect := loginAdminClient(t, ts1.URL, "admin@example.com", "super-secret-password")

			status, _, pluginsHTML := fetchBody(t, client, ts1.URL+"/admin/plugins")
			if status != http.StatusOK || !strings.Contains(pluginsHTML, "Synth Goja") || !strings.Contains(pluginsHTML, "v1.4.0") {
				t.Fatalf("expected synth-goja v1.4.0 on /admin/plugins; status=%d", status)
			}
			if !strings.Contains(pluginsHTML, `/admin/plugins/synth-goja/enable`) {
				t.Fatalf("expected synth-goja to be disabled initially")
			}
			// Route must not be active while disabled.
			if code, _, _ := fetchBody(t, noRedirect, ts1.URL+"/plugins/synth-goja/hello"); code != http.StatusNotFound {
				t.Fatalf("expected 404 before enable, got %d", code)
			}

			csrf := extractCSRF(t, pluginsHTML)
			code, _ := postFormExpectOK(t, client, ts1.URL+"/admin/plugins/synth-goja/enable", url.Values{"_csrf_token": {csrf}})
			if code != http.StatusOK {
				t.Fatalf("enable synth-goja status=%d", code)
			}

			// Exercise Goja route + redirect.
			code, _, body := fetchBody(t, client, ts1.URL+"/plugins/synth-goja/hello")
			if code != http.StatusOK || !strings.Contains(body, `"hits":1`) {
				t.Fatalf("Goja route failed: %d %s", code, body)
			}
			code, hdr, _ := fetchBody(t, noRedirect, ts1.URL+"/go-old")
			if code != http.StatusMovedPermanently || hdr.Get("Location") != "/go-new" {
				t.Fatalf("Goja redirect failed: %d %q", code, hdr.Get("Location"))
			}

			ts1.Close()
			if err := database.Close(); err != nil {
				t.Fatalf("close db 1: %v", err)
			}

			// Restart app (in stateless mode with a brand-new empty WorkDir).
			cfg2 := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "work-2-fresh", stateless)
			db2, err := db.Open(cfg2)
			if err != nil {
				t.Fatalf("db.Open 2: %v", err)
			}
			defer func() {
				if closeErr := db2.Close(); closeErr != nil {
					t.Errorf("close db 2: %v", closeErr)
				}
			}()
			h2, err := buildAppHandler(cfg2, db2, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler 2: %v", err)
			}
			ts2 := httptest.NewServer(h2)
			defer ts2.Close()

			_, noRedirect2 := loginAdminClient(t, ts2.URL, "admin@example.com", "super-secret-password")
			code, _, body = fetchBody(t, noRedirect2, ts2.URL+"/plugins/synth-goja/hello")
			if code != http.StatusOK || !strings.Contains(body, `"hits":2`) {
				t.Fatalf("after restart expected hits:2, got %d %s", code, body)
			}
			code, hdr, _ = fetchBody(t, noRedirect2, ts2.URL+"/go-old")
			if code != http.StatusMovedPermanently || hdr.Get("Location") != "/go-new" {
				t.Fatalf("after restart redirect failed: %d %q", code, hdr.Get("Location"))
			}
		})
	}
}

// TestCLIPackagesInstallOfficialKitAcceptance exercises the Phase 2A acceptance scenario
// with the real form-2.0.1.zip and redirect-2.0.0.zip archives when TYPEDOCK_PHASE2A_KIT_DIR is set.
func TestCLIPackagesInstallOfficialKitAcceptance(t *testing.T) {
	kitDir := strings.TrimSpace(os.Getenv("TYPEDOCK_PHASE2A_KIT_DIR"))
	if kitDir == "" {
		t.Skip("set TYPEDOCK_PHASE2A_KIT_DIR to run official Phase 2A ZIP acceptance tests")
	}

	formZip := filepath.Join(kitDir, "form-2.0.1.zip")
	redirectZip := filepath.Join(kitDir, "redirect-2.0.0.zip")

	verifySHA := func(path, want string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Fatalf("sha256(%s) = %s, want %s", path, got, want)
		}
	}
	verifySHA(formZip, "c1c5cd535550f6880967c81a3252b8cd62f8bfb1a778c170d10008e00149dfc8")
	verifySHA(redirectZip, "c96f517539da60806ff6dc4eff6b027ccea4a1fe028ff63f65ab9cf67fcbeecd")

	for _, stateless := range []bool{false, true} {
		modeName := "traditional"
		if stateless {
			modeName = "stateless"
		}
		t.Run(modeName, func(t *testing.T) {
			siteRoot, pluginsDir := setupIsolatedSiteRoot(t)
			sharedDir := t.TempDir()
			dbPath := filepath.Join(sharedDir, "cms.db")
			storage := newFakeStatelessStorage()
			if stateless {
				oldOverride := statelessStorageOverride
				statelessStorageOverride = storage
				t.Cleanup(func() { statelessStorageOverride = oldOverride })
			}

			cfg1 := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "work-initial", stateless)
			database, err := db.Open(cfg1)
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			if _, err := database.MigrateWithLock(); err != nil {
				t.Fatalf("MigrateWithLock: %v", err)
			}
			if _, err := database.SeedInitial(db.SeedOptions{
				SiteName:      "Official Kit Acceptance",
				AdminEmail:    "admin@example.com",
				AdminName:     "Admin",
				AdminPassword: "acceptance-password-123",
				WithDemo:      false,
			}); err != nil {
				t.Fatalf("SeedInitial: %v", err)
			}

			// 1. Confirm neither form nor redirect is recognized before install.
			hPre, err := buildAppHandler(cfg1, database, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler pre: %v", err)
			}
			tsPre := httptest.NewServer(hPre)
			preClient, _ := loginAdminClient(t, tsPre.URL, "admin@example.com", "acceptance-password-123")
			_, _, prePluginsHTML := fetchBody(t, preClient, tsPre.URL+"/admin/plugins")
			if strings.Contains(prePluginsHTML, "<code>form</code>") || strings.Contains(prePluginsHTML, "<code>redirect</code>") {
				t.Fatalf("form and redirect must not be recognized before install")
			}
			tsPre.Close()

			// 2. Install both official ZIPs via CLI.
			deps := cli.PackagesDeps{
				Config: cfg1,
				DB:     database,
				EnsureSchema: func() error {
					return ensureSchemaForCLI(cfg1, database)
				},
				BuildStorage: func() (media.KeyedStorageDriver, error) {
					return buildObjectStorage(cfg1)
				},
				RegisterNative: native.RegisterAll,
			}
			wantTarget := "filesystem"
			if stateless {
				wantTarget = "pkgstore"
			}
			for _, tc := range []struct {
				zipPath string
				wantOut string
			}{
				{formZip, "Installed plugin form 2.0.1 (" + wantTarget + ", disabled)\n"},
				{redirectZip, "Installed plugin redirect 2.0.0 (" + wantTarget + ", disabled)\n"},
			} {
				var out, errBuf bytes.Buffer
				if err := cli.RunPackages([]string{"install", "-file", tc.zipPath}, deps, &out, &errBuf); err != nil {
					t.Fatalf("install %s: %v (stderr=%s)", tc.zipPath, err, errBuf.String())
				}
				if out.String() != tc.wantOut {
					t.Fatalf("stdout = %q, want %q", out.String(), tc.wantOut)
				}
			}

			// Verify storage destinations.
			if stateless {
				pStore := pkgstore.NewStore(database, storage, cfg1.EffectiveWorkDir())
				for slug, ver := range map[string]string{"form": "2.0.1", "redirect": "2.0.0"} {
					rel, relErr := pStore.GetActive(context.Background(), pkgstore.KindPlugin, slug)
					if relErr != nil || rel == nil || rel.Version != ver || !storage.HasKey(rel.SourceKey) {
						t.Fatalf("stateless active release mismatch for %s: (%+v, %v)", slug, rel, relErr)
					}
				}
				if content.NewSiteService(database).SyncGenFresh("packages") == "" {
					t.Fatal("expected sync.packages_gen to be updated")
				}
			} else {
				for _, slug := range []string{"form", "redirect"} {
					if _, err := os.Stat(filepath.Join(pluginsDir, slug, "plugin.json")); err != nil {
						t.Fatalf("expected installed %s/plugin.json: %v", slug, err)
					}
				}
			}

			// 3. Boot app, verify admin list shows both with versions and disabled, then enable both.
			h1, err := buildAppHandler(cfg1, database, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler 1: %v", err)
			}
			ts1 := httptest.NewServer(h1)
			client, noRedirect := loginAdminClient(t, ts1.URL, "admin@example.com", "acceptance-password-123")

			_, _, pluginsHTML := fetchBody(t, client, ts1.URL+"/admin/plugins")
			for _, want := range []string{
				"Form Block", "v2.0.1", "<code>form</code>", "/admin/plugins/form/enable",
				"URL Redirects", "v2.0.0", "<code>redirect</code>", "/admin/plugins/redirect/enable",
			} {
				if !strings.Contains(pluginsHTML, want) {
					t.Fatalf("missing %q on /admin/plugins before enable", want)
				}
			}
			csrf := extractCSRF(t, pluginsHTML)
			for _, slug := range []string{"form", "redirect"} {
				code, _ := postFormExpectOK(t, client, ts1.URL+"/admin/plugins/"+slug+"/enable", url.Values{"_csrf_token": {csrf}})
				if code != http.StatusOK {
					t.Fatalf("enable %s status=%d", slug, code)
				}
			}

			// 4. Form Block: ensure contact form exists with external notifications disabled, embed in a post,
			// inspect rendered HTML action + field names, test honeypot rejection and real submission.
			_, _, formAdminBefore := fetchBody(t, client, ts1.URL+"/admin/plugins/form/_frame/")
			formCSRF := extractCSRF(t, formAdminBefore)
			// Explicitly create/ensure contact form via admin if missing, and save with notify_email=none.
			if !strings.Contains(formAdminBefore, "<code>contact</code>") {
				code, _ := postFormExpectOK(t, client, ts1.URL+"/admin/plugins/form/_frame/forms/create", url.Values{
					"_csrf_token":     {formCSRF},
					"name":            {"contact"},
					"title":           {"Contact Us"},
					"success_message": {"Thank you!"},
				})
				if code != http.StatusOK {
					t.Fatalf("create contact form status=%d", code)
				}
			}
			postSvc := content.NewPostService(database)
			bodyJSON := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Contact page"}]},{"type":"componentBlock","attrs":{"component":"form","params":{"name":"contact","slug":"contact"}}}]}`
			post, err := postSvc.Create(content.PostInput{
				Title:    "Contact Post",
				Slug:     "contact-post",
				Body:     bodyJSON,
				PostType: "post",
				Status:   "published",
			})
			if err != nil {
				t.Fatalf("create post with form block: %v", err)
			}

			pubCode, _, pubHTML := fetchBody(t, client, ts1.URL+"/posts/"+post.Slug)
			if pubCode != http.StatusOK {
				t.Fatalf("GET /posts/%s = %d", post.Slug, pubCode)
			}
			formBlockRe := regexp.MustCompile(`(?s)<form[^>]+action="([^"]+)"[^>]*class="td-form"[^>]*>(.*?)</form>`)
			formMatch := formBlockRe.FindStringSubmatch(pubHTML)
			if len(formMatch) < 3 {
				t.Fatalf("rendered td-form markup not found in public post HTML")
			}
			formAction := formMatch[1]
			formMarkup := formMatch[2]
			hiddenNameRe := regexp.MustCompile(`<input[^>]+type="hidden"[^>]+name="([^"]+)"[^>]+value="([^"]+)"`)
			hiddenMatch := hiddenNameRe.FindStringSubmatch(formMarkup)
			if len(hiddenMatch) < 3 {
				t.Fatalf("hidden form identifier field not found in rendered form: %s", formMarkup)
			}
			formIDField, formIDValue := hiddenMatch[1], hiddenMatch[2]
			for _, fieldName := range []string{`name="name"`, `name="email"`, `name="message"`, `name="_hp_website"`} {
				if !strings.Contains(formMarkup, fieldName) {
					t.Fatalf("expected rendered form field %s in public post HTML", fieldName)
				}
			}

			// Honeypot submission must be rejected and not increment submissions.
			hpCode, _ := postFormExpectOK(t, client, ts1.URL+formAction, url.Values{
				formIDField:   {formIDValue},
				"name":        {"Spam Bot"},
				"email":       {"bot@example.com"},
				"message":     {"Buy now"},
				"_hp_website": {"https://spam.example"},
			})
			if hpCode != http.StatusBadRequest {
				t.Fatalf("honeypot submission status = %d, want 400", hpCode)
			}
			_, _, formAdminAfterHP := fetchBody(t, client, ts1.URL+"/admin/plugins/form/_frame/")
			if strings.Contains(formAdminAfterHP, "Spam Bot") || !strings.Contains(formAdminAfterHP, "All (0)") {
				t.Fatalf("honeypot submission must not be recorded")
			}

			// Legitimate submission must succeed and increase submission count by 1.
			okCode, _ := postFormExpectOK(t, client, ts1.URL+formAction, url.Values{
				formIDField: {formIDValue},
				"name":      {"Hanako"},
				"email":     {"hanako@example.com"},
				"message":   {"Phase 2A acceptance check"},
			})
			if okCode != http.StatusOK && okCode != http.StatusCreated {
				t.Fatalf("valid form submission status = %d", okCode)
			}
			_, _, formAdminAfterOK := fetchBody(t, client, ts1.URL+"/admin/plugins/form/_frame/")
			if !strings.Contains(formAdminAfterOK, "All (1)") || !strings.Contains(formAdminAfterOK, "Hanako") {
				t.Fatalf("expected 1 submission for Hanako in form admin inbox")
			}

			// 5. URL Redirects: create /old -> /new (301), GET without redirect, check status, Location, hits.
			_, _, redirAdminBefore := fetchBody(t, client, ts1.URL+"/admin/plugins/redirect/_frame/")
			redirCSRF := extractCSRF(t, redirAdminBefore)
			code, _ := postFormExpectOK(t, client, ts1.URL+"/admin/plugins/redirect/_frame/create", url.Values{
				"_csrf_token": {redirCSRF},
				"source_path": {"/old"},
				"target_url":  {"/new"},
				"status_code": {"301"},
			})
			if code != http.StatusOK {
				t.Fatalf("create redirect rule status=%d", code)
			}
			rCode, rHdr, _ := fetchBody(t, noRedirect, ts1.URL+"/old")
			if rCode != http.StatusMovedPermanently || rHdr.Get("Location") != "/new" {
				t.Fatalf("GET /old = %d Location=%q, want 301 /new", rCode, rHdr.Get("Location"))
			}
			_, _, redirAdminAfter := fetchBody(t, client, ts1.URL+"/admin/plugins/redirect/_frame/")
			if !strings.Contains(redirAdminAfter, "<code>/old</code>") || !strings.Contains(redirAdminAfter, "<td>1</td>") {
				t.Fatalf("expected redirect hit count 1 in admin panel")
			}

			// Re-running CLI install for already installed ZIP must fail non-zero without altering state.
			var dupOut, dupErr bytes.Buffer
			if err := cli.RunPackages([]string{"install", "-file", formZip}, deps, &dupOut, &dupErr); err == nil {
				t.Fatal("expected duplicate CLI install of form-2.0.1.zip to fail")
			}

			ts1.Close()
			if err := database.Close(); err != nil {
				t.Fatalf("close db 1: %v", err)
			}

			// 6. Restart app (in stateless mode with a brand-new empty WorkDir) and confirm persistence.
			cfg2 := makePackagesE2EConfig(t, siteRoot, sharedDir, dbPath, pluginsDir, "work-restarted", stateless)
			db2, err := db.Open(cfg2)
			if err != nil {
				t.Fatalf("db.Open 2: %v", err)
			}
			defer func() {
				if closeErr := db2.Close(); closeErr != nil {
					t.Errorf("close db 2: %v", closeErr)
				}
			}()
			h2, err := buildAppHandler(cfg2, db2, slog.Default())
			if err != nil {
				t.Fatalf("buildAppHandler 2: %v", err)
			}
			ts2 := httptest.NewServer(h2)
			defer ts2.Close()

			client2, noRedirect2 := loginAdminClient(t, ts2.URL, "admin@example.com", "acceptance-password-123")
			_, _, pluginsAfterRestart := fetchBody(t, client2, ts2.URL+"/admin/plugins")
			for _, want := range []string{"/admin/plugins/form/disable", "/admin/plugins/redirect/disable"} {
				if !strings.Contains(pluginsAfterRestart, want) {
					t.Fatalf("expected enabled state persisted after restart (%s)", want)
				}
			}
			_, _, formAdminRestart := fetchBody(t, client2, ts2.URL+"/admin/plugins/form/_frame/")
			if !strings.Contains(formAdminRestart, "All (1)") || !strings.Contains(formAdminRestart, "Hanako") {
				t.Fatalf("expected form submission persisted after restart")
			}
			rCode2, rHdr2, _ := fetchBody(t, noRedirect2, ts2.URL+"/old")
			if rCode2 != http.StatusMovedPermanently || rHdr2.Get("Location") != "/new" {
				t.Fatalf("after restart GET /old = %d Location=%q, want 301 /new", rCode2, rHdr2.Get("Location"))
			}
			_, _, redirAdminRestart := fetchBody(t, client2, ts2.URL+"/admin/plugins/redirect/_frame/")
			if !strings.Contains(redirAdminRestart, "<td>2</td>") {
				t.Fatalf("expected redirect hit count 2 after restart")
			}
		})
	}
}

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestExternalSourceDraftTestAndSeparatedErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jobs":
			_, _ = w.Write([]byte(`{"generated_at":"2026-04-17T00:00:00Z","count":2,"items":[{"id":"j1","slug":"go-eng","title":"Go Engineer"},{"id":"j2","slug":"ui-des","title":"UI Designer"}]}`))
		case "/down":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`upstream down`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	prevClient := externalHTTPClientOverride
	externalHTTPClientOverride = upstream.Client()
	t.Cleanup(func() { externalHTTPClientOverride = prevClient })

	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.SeedInitial(db.SeedOptions{
		SiteName:      "UX Test",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
	}); err != nil {
		t.Fatal(err)
	}

	handler, _, _, err := buildApp(cfg, database, nil, nil, true)
	if err != nil {
		t.Fatalf("buildApp: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Admin login
	resp, err := client.Get(ts.URL + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: err=%v status=%d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(ts.URL+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: err=%v status=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 1. Verify /admin/external-sources/new UI improvements
	resp, err = client.Get(ts.URL + "/admin/external-sources/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/external-sources/new: err=%v status=%d", err, resp.StatusCode)
	}
	formHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	formHTML := string(formHTMLBytes)
	for _, want := range []string{
		`id="test-source-btn"`,
		`items, data.items`,
		`Authentication (Optional)`,
		`map TypeDock fields to your JSON keys`,
	} {
		if !strings.Contains(formHTML, want) {
			t.Errorf("new form HTML missing %q", want)
		}
	}
	if strings.Contains(formHTML, "Encrypted Credentials (AES-256-GCM)") {
		t.Errorf("new form HTML should no longer show cryptic 'Encrypted Credentials (AES-256-GCM)' label")
	}
	csrf = extractCSRF(t, formHTML)

	// 2. Test-draft BEFORE saving: wrong items_path -> error_kind == "mapping" with suggestion
	resp, err = client.PostForm(ts.URL+"/admin/external-sources/test-draft", url.Values{
		"_csrf_token":        {csrf},
		"provider":           {"generic_json"},
		"config[endpoint]":   {upstream.URL + "/jobs"},
		"config[items_path]": {"data.items"},
	})
	if err != nil {
		t.Fatalf("POST test-draft (bad items_path): %v", err)
	}
	var badMapResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&badMapResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || badMapResp["ok"] != false || badMapResp["error_kind"] != "mapping" {
		t.Fatalf("expected 400 mapping error, got status=%d body=%#v", resp.StatusCode, badMapResp)
	}
	if errStr, _ := badMapResp["error"].(string); !strings.Contains(errStr, "detected array path: items") {
		t.Fatalf("expected detected array path suggestion, got %q", errStr)
	}

	// 3. Test-draft BEFORE saving: valid items_path -> ok == true with sample item
	resp, err = client.PostForm(ts.URL+"/admin/external-sources/test-draft", url.Values{
		"_csrf_token":        {csrf},
		"provider":           {"generic_json"},
		"config[endpoint]":   {upstream.URL + "/jobs"},
		"config[items_path]": {"items"},
	})
	if err != nil {
		t.Fatalf("POST test-draft (valid): %v", err)
	}
	var okResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&okResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || okResp["ok"] != true || okResp["count"] != float64(2) || okResp["sample_title"] != "Go Engineer" {
		t.Fatalf("expected 200 ok draft test result, got status=%d body=%#v", resp.StatusCode, okResp)
	}

	// 4. Test-draft BEFORE saving: upstream 500 -> error_kind == "connection"
	resp, err = client.PostForm(ts.URL+"/admin/external-sources/test-draft", url.Values{
		"_csrf_token":        {csrf},
		"provider":           {"generic_json"},
		"config[endpoint]":   {upstream.URL + "/down"},
		"config[items_path]": {"items"},
	})
	if err != nil {
		t.Fatalf("POST test-draft (upstream down): %v", err)
	}
	var connErrResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&connErrResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || connErrResp["ok"] != false || connErrResp["error_kind"] != "connection" {
		t.Fatalf("expected 400 connection error, got status=%d body=%#v", resp.StatusCode, connErrResp)
	}

	// 5. Save two sources (bad mapping vs upstream down) and verify index UI + separated frontend 502 messages
	createSrc := func(name, slug, mountPath, ep, itemsPath string) string {
		t.Helper()
		r, err := client.PostForm(ts.URL+"/admin/external-sources", url.Values{
			"_csrf_token":        {csrf},
			"name":               {name},
			"slug":               {slug},
			"provider":           {"generic_json"},
			"mount_path":         {mountPath},
			"config[endpoint]":   {ep},
			"config[items_path]": {itemsPath},
			"cache_ttl_seconds":  {"60"},
		})
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("create %s: err=%v status=%d", slug, err, r.StatusCode)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		csrf = extractCSRF(t, string(b))
		return string(b)
	}

	_ = createSrc("Bad Mapping Jobs", "bad-jobs", "/bad-jobs", upstream.URL+"/jobs", "data.items")
	indexHTML := createSrc("Down Jobs", "down-jobs", "/down-jobs", upstream.URL+"/down", "items")

	// Index table must no longer have the row-level Test form action
	if strings.Contains(indexHTML, "/test\"") {
		t.Errorf("external sources index should no longer render row-level Test button")
	}

	// Frontend /bad-jobs must report an item mapping error (not generic "temporarily unavailable")
	rBad, err := http.Get(ts.URL + "/bad-jobs")
	if err != nil {
		t.Fatalf("GET /bad-jobs: %v", err)
	}
	badBodyBytes, _ := io.ReadAll(rBad.Body)
	rBad.Body.Close()
	if rBad.StatusCode != http.StatusBadGateway || !strings.Contains(string(badBodyBytes), "External source item mapping error") {
		t.Fatalf("expected 502 with mapping error message for /bad-jobs, got status=%d body=%q", rBad.StatusCode, string(badBodyBytes))
	}

	// Frontend /down-jobs must report "External source temporarily unavailable"
	rDown, err := http.Get(ts.URL + "/down-jobs")
	if err != nil {
		t.Fatalf("GET /down-jobs: %v", err)
	}
	downBodyBytes, _ := io.ReadAll(rDown.Body)
	rDown.Body.Close()
	if rDown.StatusCode != http.StatusBadGateway || !strings.Contains(string(downBodyBytes), "External source temporarily unavailable") {
		t.Fatalf("expected 502 with temporarily unavailable message for /down-jobs, got status=%d body=%q", rDown.StatusCode, string(downBodyBytes))
	}
}

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestPluginsAPIKeysAndUsersE2E(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/sub"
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
		SiteName:      "Phase 2 Test Site",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      true,
	}); err != nil {
		t.Fatal(err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	noRedirectClient := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	base := ts.URL + "/sub"

	// 1. Admin login
	resp, err := client.Get(base + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: %v %d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Enable `redirect` JS drop-in plugin + add 301 rule via iframe endpoint
	resp, err = client.Get(base + "/admin/plugins")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/plugins: %v %d", err, resp.StatusCode)
	}
	plugHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(plugHTML), "URL Redirects") {
		t.Fatalf("expected drop-in JS plugins listed on /admin/plugins")
	}
	if strings.Contains(string(plugHTML), "Backup &amp; Export") || strings.Contains(string(plugHTML), "Cloud Storage (S3 / R2)") {
		t.Fatalf("former native core modules must not be listed on /admin/plugins")
	}
	csrf = extractCSRF(t, string(plugHTML))

	resp, err = client.PostForm(base+"/admin/plugins/redirect/enable", url.Values{"_csrf_token": {csrf}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enable redirect plugin: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = client.PostForm(base+"/admin/plugins/redirect/_frame/create", url.Values{
		"_csrf_token": {csrf},
		"source_path": {"/legacy-path"},
		"target_url":  {"/posts/welcome-to-typedock"},
		"status_code": {"301"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create redirect rule: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Verify 301 redirect respects /sub base path
	resp, err = noRedirectClient.Get(base + "/legacy-path")
	if err != nil {
		t.Fatalf("GET /sub/legacy-path: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/sub/posts/welcome-to-typedock" {
		t.Fatalf("expected 301 -> /sub/posts/welcome-to-typedock, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 2b. Verify AI Writing Assistant panel in post editor toggles with simple-ai-writing plugin
	resp, err = client.Get(base + "/admin/posts/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/posts/new before ai enable: %v %d", err, resp.StatusCode)
	}
	editBefore, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(editBefore), "ai-writing-panel") {
		t.Fatalf("did not expect ai-writing-panel while simple-ai-writing is disabled")
	}
	resp, err = client.PostForm(base+"/admin/plugins/simple-ai-writing/enable", url.Values{"_csrf_token": {csrf}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enable simple-ai-writing: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()
	resp, err = client.Get(base + "/admin/posts/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/posts/new after ai enable: %v %d", err, resp.StatusCode)
	}
	editAfter, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(editAfter), "ai-writing-panel") || !strings.Contains(string(editAfter), "/sub/admin/plugins/simple-ai-writing/_frame/generate") {
		t.Fatalf("expected ai-writing-panel with basePath generate URL when simple-ai-writing is enabled")
	}

	// 3. Create API key via Admin UI and call /sub/api/v1/posts
	resp, err = client.PostForm(base+"/admin/settings/api/create", url.Values{
		"_csrf_token": {csrf},
		"name":        {"E2E Key"},
		"permissions": {"posts:read,posts:create,posts:publish"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create API key: %v %d", err, resp.StatusCode)
	}
	apiPage, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	keyMatch := regexp.MustCompile(`td_[0-9a-f]{64}`).FindString(string(apiPage))
	if keyMatch == "" {
		t.Fatalf("generated API key not found in /admin/settings/api response")
	}

	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/posts", strings.NewReader(`{"title":"From REST API","status":"published"}`))
	req.Header.Set("Authorization", "Bearer "+keyMatch)
	req.Header.Set("Content-Type", "application/json")
	apiResp, err := http.DefaultClient.Do(req)
	if err != nil || apiResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sub/api/v1/posts failed: %v %d", err, apiResp.StatusCode)
	}
	apiResp.Body.Close()

	// 4. Verify /admin/users consolidates 2FA setup (QR code + status column + sidebar You indicator)
	resp, err = client.Get(base + "/admin/users")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/users: %v %d", err, resp.StatusCode)
	}
	usersHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	usersHTML := string(usersHTMLBytes)
	if !strings.Contains(usersHTML, "data:image/png;base64,") {
		t.Fatalf("expected inline QR code data URI on /admin/users")
	}
	if !strings.Contains(usersHTML, "2FA Off") || !strings.Contains(usersHTML, "Setup 2FA") {
		t.Fatalf("expected 2FA Off & Setup 2FA indicator on /admin/users")
	}

	// Enable TOTP 2FA (also verify /admin/settings/security includes QR code), logout, login again -> 2FA challenge
	resp, err = client.Get(base + "/admin/settings/security")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/settings/security: %v %d", err, resp.StatusCode)
	}
	secHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(secHTML), "data:image/png;base64,") {
		t.Fatalf("expected inline QR code data URI on /admin/settings/security")
	}
	secretMatch := regexp.MustCompile(`name="secret" value="([A-Z2-7]+)"`).FindStringSubmatch(string(secHTML))
	if len(secretMatch) < 2 {
		t.Fatalf("pending TOTP secret not found on security page")
	}
	sigMatch := regexp.MustCompile(`name="secret_sig" value="([^"]+)"`).FindStringSubmatch(string(secHTML))
	if len(sigMatch) < 2 {
		t.Fatalf("pending TOTP secret_sig not found on security page")
	}
	totpSecret := secretMatch[1]
	totpSecretSig := sigMatch[1]
	code, err := auth.TOTPCode(totpSecret, time.Now().UTC())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	csrf = extractCSRF(t, string(secHTML))

	resp, err = client.PostForm(base+"/admin/settings/security/2fa/enable", url.Values{
		"_csrf_token": {csrf},
		"secret":      {totpSecret},
		"secret_sig":  {totpSecretSig},
		"code":        {code},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enable 2FA: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Confirm /admin/users now shows 2FA Enabled both in Users list and sidebar
	resp, err = client.Get(base + "/admin/users")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/users after 2FA enable: %v %d", err, resp.StatusCode)
	}
	usersAfterBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(usersAfterBytes), "2FA Enabled") {
		t.Fatalf("expected 2FA Enabled badge on /admin/users after enabling 2FA")
	}

	// Logout
	resp, err = client.PostForm(base+"/admin/logout", url.Values{"_csrf_token": {csrf}})
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	resp.Body.Close()

	// Login again — must redirect to /sub/admin/login/2fa
	resp, err = noRedirectClient.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil {
		t.Fatalf("re-login with 2FA: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/sub/admin/login/2fa" {
		t.Fatalf("expected 302 -> /sub/admin/login/2fa, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Accessing dashboard before 2FA must redirect back to /sub/admin/login/2fa
	resp, err = noRedirectClient.Get(base + "/admin/dashboard")
	if err != nil {
		t.Fatalf("GET dashboard before 2FA: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/sub/admin/login/2fa" {
		t.Fatalf("expected unverified 2FA session redirected to /sub/admin/login/2fa, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Submit valid non-replayed TOTP code (next 30s step within +1 skew) -> dashboard
	code, _ = auth.TOTPCode(totpSecret, time.Now().UTC().Add(30*time.Second))
	resp, err = client.PostForm(base+"/admin/login/2fa", url.Values{
		"_csrf_token": {csrf},
		"code":        {code},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login/2fa: %v %d", err, resp.StatusCode)
	}
	dashAfter2FA, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(dashAfter2FA), "Dashboard") {
		t.Fatalf("expected Dashboard after 2FA verification")
	}
}

func TestPluginComponentBlocksAndFormEndToEnd(t *testing.T) {
	wd, _ := filepath.Abs(".")
	tmp := t.TempDir()
	cfg := core.DefaultConfig(wd)
	cfg.DataDir = tmp
	cfg.DBSQLitePath = filepath.Join(tmp, "cms.db")
	cfg.AppBasePath = "/sub"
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
		SiteName:      "Blocks & Form Site",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "supersecret123",
		WithDemo:      true,
	}); err != nil {
		t.Fatal(err)
	}

	handler, err := buildAppHandler(cfg, database, nil)
	if err != nil {
		t.Fatalf("buildAppHandler: %v", err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	base := ts.URL + "/sub"

	// Login
	resp, err := client.Get(base + "/admin/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/login: %v %d", err, resp.StatusCode)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := extractCSRF(t, string(loginHTML))

	resp, err = client.PostForm(base+"/admin/login", url.Values{
		"_csrf_token": {csrf},
		"email":       {"admin@example.com"},
		"password":    {"supersecret123"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /admin/login: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Enable advanced-blocks and form plugins
	for _, slug := range []string{"advanced-blocks", "form"} {
		resp, err = client.PostForm(base+"/admin/plugins/"+slug+"/enable", url.Values{"_csrf_token": {csrf}})
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("enable %s: %v %d", slug, err, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// 1. Verify window.typedockComponentDefs on /admin/posts/new is an object map (keyed by type) with name, icon, params
	resp, err = client.Get(base + "/admin/posts/new")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /admin/posts/new: %v %d", err, resp.StatusCode)
	}
	editorHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	re := regexp.MustCompile(`window\.typedockComponentDefs\s*=\s*(\{[\s\S]*?\});`)
	m := re.FindSubmatch(editorHTML)
	if len(m) < 2 {
		t.Fatalf("window.typedockComponentDefs object map not found in editor HTML")
	}
	var compDefs map[string]struct {
		Name          string           `json:"name"`
		Icon          string           `json:"icon"`
		Params        []map[string]any `json:"params"`
		DefaultParams map[string]any   `json:"defaultParams"`
	}
	if err := json.Unmarshal(m[1], &compDefs); err != nil {
		t.Fatalf("unmarshal typedockComponentDefs: %v", err)
	}
	for _, key := range []string{"speech_bubble", "callout", "cta_button", "form"} {
		def, ok := compDefs[key]
		if !ok {
			t.Fatalf("expected component %q in typedockComponentDefs", key)
		}
		if def.Name == "" || def.Icon == "" || len(def.Params) == 0 {
			t.Fatalf("component %q missing editor metadata: %+v", key, def)
		}
	}
	if compDefs["form"].Name != "Form Block" || compDefs["form"].DefaultParams["name"] != "contact" {
		t.Fatalf("expected Form Block with defaultParams.name=contact, got %+v", compDefs["form"])
	}

	// 2. Publish a /contact Page embedding Advanced Blocks + Form Block via Tiptap componentBlock JSON
	tiptapDoc := `{"type":"doc","content":[` +
		`{"type":"componentBlock","attrs":{"component":"callout","params":{"variant":"tip","title":"Quick Note","body":"Reach out anytime."}}},` +
		`{"type":"componentBlock","attrs":{"component":"speech_bubble","params":{"speaker":"Support","text":"How can we help?","side":"left"}}},` +
		`{"type":"componentBlock","attrs":{"component":"cta_button","params":{"label":"Visit Docs","href":"https://example.com","variant":"primary","align":"center"}}},` +
		`{"type":"componentBlock","attrs":{"component":"form","params":{"name":"contact"}}}` +
		`]}`
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Contact Page"},
		"slug":        {"contact"},
		"status":      {"published"},
		"body":        {tiptapDoc},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create contact page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Visit /sub/contact and verify all 4 blocks rendered
	resp, err = http.Get(base + "/contact")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/contact: %v %d", err, resp.StatusCode)
	}
	contactHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	contactHTML := string(contactHTMLBytes)
	for _, want := range []string{
		`td-callout-tip`,
		`Quick Note`,
		`td-speech-bubble`,
		`How can we help?`,
		`td-cta-btn`,
		`Visit Docs`,
		`class="td-form"`,
		`action="/sub/plugins/form/submit"`,
		`name="form_name" value="contact"`,
	} {
		if !strings.Contains(contactHTML, want) {
			t.Fatalf("expected %q in rendered /sub/contact page, got:\n%s", want, contactHTML)
		}
	}

	// 3. Standalone form route is intentionally removed (Form Block is embed-only)
	resp, err = http.Get(base + "/plugins/form/view?slug=contact")
	if err != nil {
		t.Fatalf("GET removed /plugins/form/view: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for removed standalone form view route, got %d", resp.StatusCode)
	}

	// 4. Edit default contact form block via admin UI (add custom field + update title)
	resp, err = client.Get(base + "/admin/plugins/form/_frame/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET form admin index: %v %d", err, resp.StatusCode)
	}
	indexHTMLBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	indexHTML := string(indexHTMLBytes)
	if !strings.Contains(indexHTML, "Form Blocks") || strings.Contains(indexHTML, "/plugins/form/view") {
		t.Fatalf("expected Form Blocks admin UI without standalone Open link, got:\n%s", indexHTML)
	}

	resp, err = client.Get(base + "/admin/plugins/form/_frame/forms/edit?name=contact")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET form block edit page: %v %d", err, resp.StatusCode)
	}
	editFormHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(editFormHTML), "Edit Form Block:") {
		t.Fatalf("expected form block edit screen")
	}

	updatedFields := `[{"name":"name","label":"Full Name","type":"text","required":true},{"name":"company","label":"Company","type":"text","required":false},{"name":"message","label":"Message","type":"textarea","required":true}]`
	resp, err = client.PostForm(base+"/admin/plugins/form/_frame/forms/update", url.Values{
		"_csrf_token":     {csrf},
		"name":            {"contact"},
		"title":           {"Support Contact"},
		"success_message": {"Thanks for reaching out!"},
		"fields_json":     {updatedFields},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST form update: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// Updated fields immediately appear on the embedded /sub/contact page
	resp, err = http.Get(base + "/contact")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET updated /sub/contact: %v %d", err, resp.StatusCode)
	}
	updatedContactBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	updatedContact := string(updatedContactBytes)
	if !strings.Contains(updatedContact, `name="company"`) || !strings.Contains(updatedContact, "Full Name") {
		t.Fatalf("expected updated company & Full Name fields on embedded /sub/contact page, got:\n%s", updatedContact)
	}

	// 5. Create & Delete another form block ("feedback") and verify embedded rendering
	resp, err = client.PostForm(base+"/admin/plugins/form/_frame/forms/create", url.Values{
		"_csrf_token":     {csrf},
		"name":            {"feedback"},
		"title":           {"Feedback"},
		"success_message": {"Got it!"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create feedback form block: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	feedbackDoc := `{"type":"doc","content":[{"type":"componentBlock","attrs":{"component":"form","params":{"name":"feedback"}}}]}`
	resp, err = client.PostForm(base+"/admin/posts", url.Values{
		"_csrf_token": {csrf},
		"post_type":   {"page"},
		"title":       {"Feedback Page"},
		"slug":        {"feedback-page"},
		"status":      {"published"},
		"body":        {feedbackDoc},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("create feedback page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = http.Get(base + "/feedback-page")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/feedback-page before delete: %v %d", err, resp.StatusCode)
	}
	fbBeforeBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(fbBeforeBytes), `name="form_name" value="feedback"`) {
		t.Fatalf("expected embedded feedback form block before delete, got:\n%s", string(fbBeforeBytes))
	}

	resp, err = client.PostForm(base+"/admin/plugins/form/_frame/forms/delete", url.Values{
		"_csrf_token": {csrf},
		"name":        {"feedback"},
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("delete feedback form block: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()

	resp, err = http.Get(base + "/feedback-page")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /sub/feedback-page after delete: %v %d", err, resp.StatusCode)
	}
	fbAfterBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(fbAfterBytes), "Form block not found: feedback") {
		t.Fatalf("expected missing form block notice after delete, got:\n%s", string(fbAfterBytes))
	}
}

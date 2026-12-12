package native

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin"
)

func setupNativeTestEnv(t *testing.T) (*plugin.Manager, *core.Config, *db.DB, *content.PostService, *media.Service) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := core.LoadConfig(tmp, filepath.Join(tmp, "storage"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	database, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	site := content.NewSiteService(database)
	posts := content.NewPostService(database)
	cats := content.NewCategoryService(database)
	tags := content.NewTagService(database)
	med := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	comps := component.NewRegistry()
	mgr := plugin.NewManager(cfg, database, site, posts, cats, tags, med, comps, nil)
	return mgr, cfg, database, posts, med
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 180, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return jpgBuf.Bytes()
}

func TestBackupPluginCreateVerifyDelete(t *testing.T) {
	mgr, cfg, _, _, _ := setupNativeTestEnv(t)
	bp := NewBackupPlugin()
	mgr.RegisterNative(bp)
	if err := mgr.Enable("backup"); err != nil {
		t.Fatalf("Enable backup: %v", err)
	}

	// Place a sample file in uploads
	sampleUpload := filepath.Join(cfg.UploadsDir(), "2026", "hello.txt")
	if err := os.MkdirAll(filepath.Dir(sampleUpload), 0o755); err != nil {
		t.Fatalf("mkdir upload: %v", err)
	}
	if err := os.WriteFile(sampleUpload, []byte("sample-upload-bytes"), 0o644); err != nil {
		t.Fatalf("write upload: %v", err)
	}

	rec, err := bp.CreateBackup("pre-release snapshot")
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if rec.SizeBytes <= 0 {
		t.Fatalf("expected non-empty backup zip, got %d bytes", rec.SizeBytes)
	}

	// Inspect ZIP contents
	zr, err := zip.OpenReader(filepath.Join(cfg.BackupsDir(), rec.Filename))
	if err != nil {
		t.Fatalf("open backup zip: %v", err)
	}
	entries := map[string]bool{}
	for _, f := range zr.File {
		entries[f.Name] = true
	}
	_ = zr.Close()

	for _, want := range []string{"cms.db", "site_options.json", "uploads/2026/hello.txt"} {
		if !entries[want] {
			t.Errorf("expected %q in backup zip, got entries: %#v", want, entries)
		}
	}

	list, err := bp.ListBackups()
	if err != nil || len(list) != 1 || list[0].Note != "pre-release snapshot" {
		t.Fatalf("ListBackups unexpected: %v %#v", err, list)
	}

	if err := bp.DeleteBackup(rec.ID); err != nil {
		t.Fatalf("DeleteBackup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.BackupsDir(), rec.Filename)); !os.IsNotExist(err) {
		t.Fatalf("expected zip file removed after DeleteBackup")
	}
}

func TestWordPressImportPluginWXR(t *testing.T) {
	mgr, _, _, posts, _ := setupNativeTestEnv(t)
	wp := NewWordPressImportPlugin()
	mgr.RegisterNative(wp)
	if err := mgr.Enable("import-wordpress"); err != nil {
		t.Fatalf("Enable import-wordpress: %v", err)
	}

	wxr := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"
	xmlns:excerpt="http://wordpress.org/export/1.2/excerpt/"
	xmlns:content="http://purl.org/rss/1.0/modules/content/"
	xmlns:wp="http://wordpress.org/export/1.2/">
<channel>
	<item>
		<title>Migrating from WordPress</title>
		<wp:post_id>101</wp:post_id>
		<wp:post_name>migrating-from-wp</wp:post_name>
		<wp:post_type>post</wp:post_type>
		<wp:status>publish</wp:status>
		<wp:post_date_gmt>2026-01-15 09:00:00</wp:post_date_gmt>
		<content:encoded><![CDATA[<!-- wp:heading --><h2>Hello Go</h2><!-- /wp:heading --><p>Fast <strong>single binary</strong> with <a href="https://typedock.dev">TypeDock</a>.</p><ul><li>FastCGI</li><li>SQLite</li></ul>]]></content:encoded>
		<excerpt:encoded><![CDATA[Quick migration guide]]></excerpt:encoded>
		<category domain="category" nicename="engineering"><![CDATA[Engineering]]></category>
		<category domain="post_tag" nicename="golang"><![CDATA[Golang]]></category>
	</item>
	<item>
		<title>About Us</title>
		<wp:post_id>102</wp:post_id>
		<wp:post_name>about-us</wp:post_name>
		<wp:post_type>page</wp:post_type>
		<wp:status>publish</wp:status>
		<content:encoded><![CDATA[<p>Welcome to our site.</p>]]></content:encoded>
	</item>
</channel>
</rss>`

	rep, err := wp.ImportWXR(strings.NewReader(wxr), "")
	if err != nil {
		t.Fatalf("ImportWXR: %v", err)
	}
	if rep.Imported != 2 || rep.Skipped != 0 || len(rep.Errors) != 0 {
		t.Fatalf("unexpected import report: %#v", rep)
	}

	p, err := posts.GetBySlug("migrating-from-wp", "post", false)
	if err != nil || p == nil {
		t.Fatalf("imported post not found: %v", err)
	}
	if !strings.Contains(p.Body, `"type":"heading"`) || !strings.Contains(p.Body, `"type":"bulletList"`) || !strings.Contains(p.Body, `"type":"bold"`) {
		t.Fatalf("unexpected Tiptap JSON: %s", p.Body)
	}
	if len(p.Categories) != 1 || p.Categories[0].Name != "Engineering" {
		t.Fatalf("expected Engineering category attached, got: %#v", p.Categories)
	}
	if len(p.Tags) != 1 || p.Tags[0].Name != "Golang" {
		t.Fatalf("expected Golang tag attached, got: %#v", p.Tags)
	}

	// Second run must skip both duplicates
	rep2, err := wp.ImportWXR(strings.NewReader(wxr), "")
	if err != nil {
		t.Fatalf("second ImportWXR: %v", err)
	}
	if rep2.Imported != 0 || rep2.Skipped != 2 {
		t.Fatalf("expected duplicate guard to skip 2 items, got: %#v", rep2)
	}
}

func TestWordPressImportHierarchySlugsMediaAndWarnings(t *testing.T) {
	mgr, _, _, posts, med := setupNativeTestEnv(t)
	wp := NewWordPressImportPlugin()
	mgr.RegisterNative(wp)
	if err := mgr.Enable("import-wordpress"); err != nil {
		t.Fatalf("Enable import-wordpress: %v", err)
	}

	jpgBytes := makeTestJPEG(t, 120, 80)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wp-content/uploads/guide.jpg", "/wp-content/uploads/hero.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpgBytes)
		default:
			// Simulate resized variant 404 to test fallback to original full URL.
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	wxr := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"
	xmlns:excerpt="http://wordpress.org/export/1.2/excerpt/"
	xmlns:content="http://purl.org/rss/1.0/modules/content/"
	xmlns:wp="http://wordpress.org/export/1.2/">
<channel>
	<item>
		<title>Guide Image</title>
		<wp:post_id>501</wp:post_id>
		<wp:post_type>attachment</wp:post_type>
		<wp:attachment_url>` + srv.URL + `/wp-content/uploads/guide.jpg</wp:attachment_url>
		<wp:postmeta>
			<wp:meta_key>_wp_attachment_image_alt</wp:meta_key>
			<wp:meta_value>Guide Alt Text</wp:meta_value>
		</wp:postmeta>
	</item>
	<item>
		<title>Hero Image</title>
		<wp:post_id>502</wp:post_id>
		<wp:post_type>attachment</wp:post_type>
		<wp:attachment_url>` + srv.URL + `/wp-content/uploads/hero.jpg</wp:attachment_url>
	</item>
	<!-- Child page intentionally appears BEFORE its parent in XML -->
	<item>
		<title>プライバシーポリシー</title>
		<wp:post_id>243</wp:post_id>
		<wp:post_parent>252</wp:post_parent>
		<wp:menu_order>15</wp:menu_order>
		<wp:post_name>privacy</wp:post_name>
		<wp:post_type>page</wp:post_type>
		<wp:status>publish</wp:status>
		<content:encoded><![CDATA[<figure class="wp-block-image"><img src="` + srv.URL + `/wp-content/uploads/guide-1024x576.jpg" alt="" /><figcaption>Guide screen</figcaption></figure>]]></content:encoded>
	</item>
	<item>
		<title>ポリシー</title>
		<wp:post_id>252</wp:post_id>
		<wp:post_parent>0</wp:post_parent>
		<wp:menu_order>5</wp:menu_order>
		<wp:post_name>policy</wp:post_name>
		<wp:post_type>page</wp:post_type>
		<wp:status>publish</wp:status>
		<content:encoded><![CDATA[<p>Policy hub</p><p>[hubspot type="form" portal="123" id="abc"]</p>]]></content:encoded>
	</item>
	<item>
		<title>資料アップロード手順</title>
		<wp:post_id>301</wp:post_id>
		<wp:post_name>%e8%b3%87%e6%96%99</wp:post_name>
		<wp:post_type>post</wp:post_type>
		<wp:status>publish</wp:status>
		<content:encoded><![CDATA[<p><img src="` + srv.URL + `/wp-content/uploads/guide.jpg" /></p>]]></content:encoded>
		<wp:postmeta>
			<wp:meta_key>_thumbnail_id</wp:meta_key>
			<wp:meta_value>502</wp:meta_value>
		</wp:postmeta>
	</item>
	<item>
		<title>BetterDocs Item</title>
		<wp:post_id>401</wp:post_id>
		<wp:post_type>docs</wp:post_type>
		<wp:status>publish</wp:status>
	</item>
	<item>
		<title>FAQ Item</title>
		<wp:post_id>402</wp:post_id>
		<wp:post_type>betterdocs_faq</wp:post_type>
		<wp:status>publish</wp:status>
	</item>
</channel>
</rss>`

	rep, err := wp.ImportWXRWithOptions(strings.NewReader(wxr), "", WordPressImportOptions{
		SourceName:    "support.xml",
		DownloadMedia: true,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("ImportWXRWithOptions: %v", err)
	}
	if rep.Imported != 3 || rep.Skipped != 0 || len(rep.Errors) != 0 {
		t.Fatalf("unexpected report counts: %#v", rep)
	}
	if rep.MediaImported != 2 || rep.MediaReused < 1 || rep.MediaFailed != 0 {
		t.Fatalf("unexpected media stats: %#v", rep)
	}
	if rep.SkippedTypes["docs"] != 1 || rep.SkippedTypes["betterdocs_faq"] != 1 {
		t.Fatalf("expected skipped custom post types, got: %#v", rep.SkippedTypes)
	}
	if len(rep.ShortcodeWarnings) != 1 || !strings.Contains(rep.ShortcodeWarnings[0], "hubspot") {
		t.Fatalf("expected hubspot shortcode warning, got: %#v", rep.ShortcodeWarnings)
	}

	// Verify parent/child hierarchy & sort_order
	parentPage, err := posts.GetBySlug("policy", "page", false)
	if err != nil || parentPage == nil {
		t.Fatalf("parent page not found: %v", err)
	}
	childPage, err := posts.GetBySlug("policy/privacy", "page", false)
	if err != nil || childPage == nil {
		t.Fatalf("child page at policy/privacy not found: %v", err)
	}
	if childPage.ParentID != parentPage.ID || childPage.SortOrder != 15 || parentPage.SortOrder != 5 {
		t.Fatalf("unexpected hierarchy/sort_order: parent=%+v child=%+v", parentPage, childPage)
	}
	// Verify child page image URL was rewritten from resized URL via fallback to full URL.
	if strings.Contains(childPage.Body, srv.URL) || !strings.Contains(childPage.Body, `"/uploads/`) {
		t.Fatalf("expected childPage image URL rewritten to local /uploads/, got: %s", childPage.Body)
	}

	// Verify percent-decoded Japanese slug and featured image (_thumbnail_id -> OGImageID)
	jaPost, err := posts.GetBySlug("資料", "post", false)
	if err != nil || jaPost == nil {
		t.Fatalf("Japanese decoded slug post '資料' not found: %v", err)
	}
	if jaPost.OGImageID == "" {
		t.Fatalf("expected OGImageID populated from _thumbnail_id")
	}
	if ogItem, err := med.GetByID(jaPost.OGImageID, ""); err != nil || ogItem == nil {
		t.Fatalf("featured image media record missing: %v", err)
	}
	if strings.Contains(jaPost.Body, srv.URL) || !strings.Contains(jaPost.Body, `"/uploads/`) {
		t.Fatalf("expected jaPost image URL rewritten to local /uploads/, got: %s", jaPost.Body)
	}

	// Verify latest report persisted in imports table and rendered on admin GET /
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	wp.handleIndex(rec, req)
	htmlBody := rec.Body.String()
	for _, want := range []string{"Latest Import Report", "support.xml", "docs", "betterdocs_faq", "hubspot"} {
		if !strings.Contains(htmlBody, want) {
			t.Errorf("admin index HTML missing %q:\n%s", want, htmlBody)
		}
	}
}

func TestWordPressHTMLToTiptapTable(t *testing.T) {
	wpHTML := `
	<!-- wp:table -->
	<figure class="wp-block-table">
		<table>
			<thead>
				<tr><th>Plan</th><th>Price</th></tr>
			</thead>
			<tbody>
				<tr><td><strong>Pro</strong></td><td>$10</td></tr>
				<tr><td colspan="2">All features included</td></tr>
				<tr><td></td><td>Custom</td></tr>
			</tbody>
		</table>
		<figcaption>Pricing comparison</figcaption>
	</figure>
	<!-- /wp:table -->`

	bodyJSON := HTMLToTiptapJSON(wpHTML)
	for _, want := range []string{
		`"type":"table"`,
		`"type":"tableRow"`,
		`"type":"tableHeader"`,
		`"type":"tableCell"`,
		`"colspan":2`,
		`"Pricing comparison"`,
	} {
		if !strings.Contains(bodyJSON, want) {
			t.Errorf("HTMLToTiptapJSON missing %s:\n%s", want, bodyJSON)
		}
	}

	rendered := content.NewTiptapRenderer(nil).Render(bodyJSON)
	for _, want := range []string{
		`<div class="table-wrapper"><table><thead><tr><th><p>Plan</p></th><th><p>Price</p></th></tr></thead><tbody>`,
		`<tr><td><p><strong>Pro</strong></p></td><td><p>$10</p></td></tr>`,
		`<tr><td colspan="2"><p>All features included</p></td></tr>`,
		`<tr><td></td><td><p>Custom</p></td></tr>`,
		`</tbody></table></div><p>Pricing comparison</p>`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered HTML missing %q:\n%s", want, rendered)
		}
	}
}

func TestImageOptimizerPluginResizeAndAutoHook(t *testing.T) {
	mgr, _, _, _, med := setupNativeTestEnv(t)
	opt := NewImageOptimizerPlugin()
	mgr.RegisterNative(opt)
	_ = mgr.Site.Set("plugin.image-optimizer.max_width", 400, "plugin:image-optimizer")
	_ = mgr.Site.Set("plugin.image-optimizer.jpeg_quality", 75, "plugin:image-optimizer")

	jpgBytes := makeTestJPEG(t, 1200, 600)

	// 1. Upload BEFORE enabling plugin -> untouched 1200x600
	uploaded, err := med.Upload("wide-before.jpg", bytes.NewReader(jpgBytes), "", "")
	if err != nil {
		t.Fatalf("media Upload before enable: %v", err)
	}
	if uploaded.Width != 1200 || uploaded.Height != 600 {
		t.Fatalf("unexpected dims before enable: %dx%d", uploaded.Width, uploaded.Height)
	}

	// 2. Enable plugin -> OptimizeAll resizes previously uploaded media
	if err := mgr.Enable("image-optimizer"); err != nil {
		t.Fatalf("Enable image-optimizer: %v", err)
	}
	stats, err := opt.OptimizeAll()
	if err != nil {
		t.Fatalf("OptimizeAll: %v", err)
	}
	if stats.Scanned != 1 || stats.Optimized != 1 || stats.BytesSaved <= 0 {
		t.Fatalf("unexpected optimize stats: %#v", stats)
	}
	updated, err := med.GetByID(uploaded.ID, "")
	if err != nil || updated.Width != 400 || updated.Height != 200 {
		t.Fatalf("expected resized dims 400x200 after OptimizeAll, got %#v (%v)", updated, err)
	}

	// 3. Upload WHILE plugin is enabled -> automatically resized & compressed on upload!
	autoItem, err := med.Upload("wide-auto.jpg", bytes.NewReader(jpgBytes), "", "")
	if err != nil {
		t.Fatalf("media Upload while enabled: %v", err)
	}
	if autoItem.Width != 400 || autoItem.Height != 200 {
		t.Fatalf("expected auto-hook dims 400x200, got %dx%d", autoItem.Width, autoItem.Height)
	}
	if autoItem.FileSize >= int64(len(jpgBytes)) {
		t.Fatalf("expected compressed size < %d, got %d", len(jpgBytes), autoItem.FileSize)
	}

	// 4. Disable plugin -> hook cleared, subsequent upload stays 1200x600
	if err := mgr.Disable("image-optimizer"); err != nil {
		t.Fatalf("Disable image-optimizer: %v", err)
	}
	afterDisable, err := med.Upload("wide-after.jpg", bytes.NewReader(jpgBytes), "", "")
	if err != nil {
		t.Fatalf("media Upload after disable: %v", err)
	}
	if afterDisable.Width != 1200 || afterDisable.Height != 600 {
		t.Fatalf("expected untouched 1200x600 after disable, got %dx%d", afterDisable.Width, afterDisable.Height)
	}
}

func TestCloudStorageS3SigV4(t *testing.T) {
	var mu sync.Mutex
	store := map[string][]byte{}
	var lastAuth, lastDate, lastHash string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		lastAuth = r.Header.Get("Authorization")
		lastDate = r.Header.Get("X-Amz-Date")
		lastHash = r.Header.Get("X-Amz-Content-Sha256")
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			store[r.URL.Path] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			b, ok := store[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		case http.MethodDelete:
			delete(store, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client := NewS3Client(S3Config{
		Endpoint:  srv.URL,
		Region:    "auto",
		Bucket:    "typedock-media",
		AccessKey: "AKIA_TEST_KEY",
		SecretKey: "SECRET_TEST_KEY",
		PathStyle: true,
	})

	if err := client.TestConnection(); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if !strings.HasPrefix(lastAuth, "AWS4-HMAC-SHA256 Credential=AKIA_TEST_KEY/") || lastDate == "" || lastHash == "" {
		t.Fatalf("invalid SigV4 headers: auth=%q date=%q hash=%q", lastAuth, lastDate, lastHash)
	}

	if err := client.PutObject("2026/logo.txt", "text/plain", []byte("cloud-bytes")); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	got, err := client.GetObject("2026/logo.txt")
	if err != nil || string(got) != "cloud-bytes" {
		t.Fatalf("GetObject mismatch: %v %q", err, string(got))
	}
	if err := client.DeleteObject("2026/logo.txt"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := client.GetObject("2026/logo.txt"); err == nil {
		t.Fatal("expected 404 after DeleteObject")
	}
}

func TestCloudStorageMediaUploadAndDeleteHook(t *testing.T) {
	var mu sync.Mutex
	store := map[string][]byte{}
	deletedPaths := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			store[r.URL.Path] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			delete(store, r.URL.Path)
			deletedPaths = append(deletedPaths, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	mgr, cfg, _, _, med := setupNativeTestEnv(t)
	cs := NewCloudStoragePlugin()
	cs.TestHTTPClient = srv.Client()
	opt := NewImageOptimizerPlugin()
	mgr.RegisterNative(cs)
	mgr.RegisterNative(opt)

	if err := mgr.Enable("cloud-storage"); err != nil {
		t.Fatalf("Enable cloud-storage: %v", err)
	}
	if err := mgr.Enable("image-optimizer"); err != nil {
		t.Fatalf("Enable image-optimizer: %v", err)
	}
	_ = mgr.Site.Set("plugin.image-optimizer.max_width", 300, "plugin:image-optimizer")

	// 1. Before S3 credentials are configured -> graceful fallback to local storage
	localItem, err := med.Upload("local.txt", strings.NewReader("hello local"), "", "")
	if err != nil {
		t.Fatalf("Upload fallback: %v", err)
	}
	if strings.HasPrefix(localItem.Path, "http") {
		t.Fatalf("expected local relative path when S3 unconfigured, got %q", localItem.Path)
	}
	if _, err := os.Stat(filepath.Join(cfg.UploadsDir(), filepath.FromSlash(localItem.Path))); err != nil {
		t.Fatalf("expected local file to exist: %v", err)
	}

	// 2. Configure S3 credentials + CDN PublicURL -> upload optimizes AND offloads to S3
	_ = mgr.Site.Set("plugin.cloud-storage.endpoint", srv.URL, "plugin:cloud-storage")
	_ = mgr.Site.Set("plugin.cloud-storage.region", "auto", "plugin:cloud-storage")
	_ = mgr.Site.Set("plugin.cloud-storage.bucket", "td-bucket", "plugin:cloud-storage")
	_ = mgr.Site.Set("plugin.cloud-storage.access_key", "AKIA_HOOK", "plugin:cloud-storage")
	_ = mgr.Site.Set("plugin.cloud-storage.secret_key", "SECRET_HOOK", "plugin:cloud-storage")
	_ = mgr.Site.Set("plugin.cloud-storage.public_url", "https://cdn.example.com", "plugin:cloud-storage")
	_ = mgr.Site.Set("plugin.cloud-storage.path_style", "1", "plugin:cloud-storage")

	jpgBytes := makeTestJPEG(t, 900, 600)
	cloudItem, err := med.Upload("hero.jpg", bytes.NewReader(jpgBytes), "", "/sub")
	if err != nil {
		t.Fatalf("Upload with cloud-storage + optimizer: %v", err)
	}
	if !strings.HasPrefix(cloudItem.URL, "https://cdn.example.com/uploads/") {
		t.Fatalf("expected CDN URL, got %q", cloudItem.URL)
	}
	if cloudItem.Width != 300 || cloudItem.Height != 200 {
		t.Fatalf("expected optimizer to resize before offload (300x200), got %dx%d", cloudItem.Width, cloudItem.Height)
	}

	mu.Lock()
	storeCount := len(store)
	mu.Unlock()
	if storeCount != 1 {
		t.Fatalf("expected 1 object in mock S3, got %d", storeCount)
	}

	// Verify DB persists CDN URL directly
	fetched, err := med.GetByID(cloudItem.ID, "/sub")
	if err != nil || fetched == nil || fetched.URL != cloudItem.URL {
		t.Fatalf("GetByID mismatch: %#v (%v)", fetched, err)
	}

	// 3. Delete media -> deletes from mock S3
	if err := med.Delete(cloudItem.ID); err != nil {
		t.Fatalf("Delete cloud media: %v", err)
	}
	mu.Lock()
	remaining := len(store)
	delCount := len(deletedPaths)
	mu.Unlock()
	if remaining != 0 || delCount != 1 {
		t.Fatalf("expected S3 object deleted (remaining=%d, deleted=%v)", remaining, deletedPaths)
	}
}

func TestOptimizeFileBlocksDecompressionBomb(t *testing.T) {
	// Construct a tiny forged PNG file whose IHDR claims 20000x20000 pixels (400 MP).
	// OptimizeFile must inspect DecodeConfig and reject it before calling image.Decode.
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], 20000)
	binary.BigEndian.PutUint32(ihdr[4:8], 20000)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ihdr)))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr)
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...))
	binary.BigEndian.PutUint32(lenBuf[:], crc)
	buf.Write(lenBuf[:])

	bombPath := filepath.Join(t.TempDir(), "bomb.png")
	if err := os.WriteFile(bombPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := OptimizeFile(bombPath, 1920, 82); err == nil || !strings.Contains(err.Error(), "exceed safety limits") {
		t.Fatalf("expected OptimizeFile to reject 20000x20000 decompression bomb, got err=%v", err)
	}
}

func TestS3ClientSecurityGuards(t *testing.T) {
	// 1. Bucket injection must be rejected
	badBucket := NewS3Client(S3Config{
		Endpoint: "https://s3.example.com",
		Bucket:   "evil.com#",
	})
	if _, err := badBucket.objectURL("test.jpg"); err == nil {
		t.Fatal("expected bucket with # to be rejected")
	}

	// 2. Cloud metadata SSRF endpoint must be blocked by safe dialer
	metaClient := NewS3Client(S3Config{
		Endpoint:  "http://169.254.169.254",
		Bucket:    "latest",
		AccessKey: "AKIA",
		SecretKey: "SECRET",
		PathStyle: true,
	})
	if err := metaClient.TestConnection(); err == nil {
		t.Fatal("expected S3Client to block cloud metadata IP 169.254.169.254")
	}

	// 3. Redirects must NOT be followed (prevents SigV4 Authorization credential exfiltration)
	var leakHit bool
	leakSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer leakSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, leakSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirSrv.Close()

	redirClient := NewS3Client(S3Config{
		Endpoint:  redirSrv.URL,
		Bucket:    "my-bucket",
		AccessKey: "AKIA_SECRET",
		SecretKey: "SECRET_KEY",
		PathStyle: true,
	})
	if err := redirClient.PutObject("a.txt", "text/plain", []byte("hi")); err == nil {
		t.Fatal("expected 307 redirect on PutObject to fail rather than follow")
	}
	if leakHit {
		t.Fatal("S3Client followed redirect and leaked SigV4 request to secondary server!")
	}
}

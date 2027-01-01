package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/plugin/native"
)

func buildTestBombPNG(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	var ihdr bytes.Buffer
	_ = binary.Write(&ihdr, binary.BigEndian, width)
	_ = binary.Write(&ihdr, binary.BigEndian, height)
	ihdr.Write([]byte{8, 2, 0, 0, 0})

	writeChunk := func(typ string, payload []byte) {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(payload)))
		buf.WriteString(typ)
		buf.Write(payload)
		crc := crc32.NewIEEE()
		_, _ = crc.Write([]byte(typ))
		_, _ = crc.Write(payload)
		_ = binary.Write(&buf, binary.BigEndian, crc.Sum32())
	}
	writeChunk("IHDR", ihdr.Bytes())
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestImageOptimizerWebPThumbnailsSecurityAndRenderSrcsetE2E(t *testing.T) {
	_, _, database, base := setupStandardCoreTestServer(t, "")
	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, base, "admin@example.com", "password12345")

	// 0. Fresh site starts with image-optimizer, WebP conversion, and thumbnails enabled by default.
	siteSvc := content.NewSiteService(database)
	defaultSt := native.LoadImageOptimizerSettings(siteSvc)
	if !defaultSt.Enabled || !defaultSt.ConvertWebP || !defaultSt.GenerateThumbnails {
		t.Fatalf("expected image-optimizer defaults ON on fresh site, got %+v", defaultSt)
	}

	// 1. Save Image Optimizer settings with custom max_width & quality.
	resp, err := client.PostForm(base+"/admin/settings/media/optimizer", url.Values{
		"_csrf_token":         {csrf},
		"enabled":             {"1"},
		"convert_webp":        {"1"},
		"generate_thumbnails": {"1"},
		"max_width":           {"1600"},
		"jpeg_quality":        {"80"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save optimizer settings status = %d", resp.StatusCode)
	}

	// Reload /admin/settings/media and verify persisted settings.
	siteSvc.InvalidateCache()
	st := native.LoadImageOptimizerSettings(siteSvc)
	if !st.Enabled || !st.ConvertWebP || !st.GenerateThumbnails || st.MaxWidth != 1600 || st.JPEGQuality != 80 {
		t.Fatalf("unexpected persisted optimizer settings: %+v", st)
	}

	// 2. Security status codes on /admin/api/media/upload:
	// 2a. Unsupported SVG -> 415
	code, _, _ := postMultipartForm(t, client, base+"/admin/api/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "xss.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	if code != http.StatusUnsupportedMediaType {
		t.Fatalf("SVG upload status = %d, want 415", code)
	}

	// 2b. Decompression bomb PNG -> 422
	code, _, _ = postMultipartForm(t, client, base+"/admin/api/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "bomb.png", buildTestBombPNG(20000, 20000))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("bomb PNG upload status = %d, want 422", code)
	}

	// 2c. Corrupted JPEG -> 400
	code, _, _ = postMultipartForm(t, client, base+"/admin/api/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "broken.jpg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01})
	if code != http.StatusBadRequest {
		t.Fatalf("corrupted JPEG upload status = %d, want 400", code)
	}

	// 3. Upload a 1800x900 JPEG -> automatically resized to 1600x800 WebP + 400w/800w/1200w variants!
	largeJPG := makeLargeTestJPEG(t, 1800, 900)
	code, upBody, _ := postMultipartForm(t, client, base+"/admin/api/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "hero-photo.jpg", largeJPG)
	if code != http.StatusOK {
		t.Fatalf("hero-photo upload status = %d body=%s", code, upBody)
	}
	var upResp struct {
		OK    bool `json:"ok"`
		Media struct {
			ID           string `json:"id"`
			URL          string `json:"url"`
			ThumbnailURL string `json:"thumbnail_url"`
			MimeType     string `json:"mime_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			Variants     []struct {
				Name   string `json:"name"`
				URL    string `json:"url"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
			} `json:"variants"`
		} `json:"media"`
	}
	if err := json.Unmarshal([]byte(upBody), &upResp); err != nil {
		t.Fatalf("unmarshal upload response: %v (%s)", err, upBody)
	}
	if !upResp.OK || upResp.Media.MimeType != "image/webp" || upResp.Media.Width != 1600 || upResp.Media.Height != 800 {
		t.Fatalf("unexpected optimized upload response: %+v", upResp)
	}
	if len(upResp.Media.Variants) != 3 || !strings.HasSuffix(upResp.Media.ThumbnailURL, "-400w.webp") {
		t.Fatalf("expected 3 variants and 400w thumbnail_url, got %+v", upResp.Media)
	}

	// Verify the 400w variant URL is actually served over HTTP.
	vResp, err := http.Get(base + upResp.Media.ThumbnailURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := vResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if vResp.StatusCode != http.StatusOK {
		t.Fatalf("GET variant %s status = %d", upResp.Media.ThumbnailURL, vResp.StatusCode)
	}

	// 4. Publish a post referencing ONLY plain img src (and og_image_url = main URL).
	postSvc := content.NewPostService(database)
	var adminID string
	if err := database.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	bodyJSON := `{"type":"doc","content":[{"type":"image","attrs":{"src":"` + upResp.Media.URL + `","alt":"Hero Photo"}}]}`
	p, err := postSvc.Create(content.PostInput{
		Title:     "Responsive WebP Post",
		Slug:      "responsive-webp-post",
		Body:      bodyJSON,
		PostType:  "post",
		Status:    "published",
		AuthorID:  adminID,
		OGImageID: upResp.Media.ID,
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}

	// 5. Render public post page -> srcset is injected at render time while stored body keeps plain img src.
	postResp, err := http.Get(base + "/posts/" + p.Slug)
	if err != nil {
		t.Fatal(err)
	}
	postHTMLBytes, err := io.ReadAll(postResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := postResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("GET post status = %d", postResp.StatusCode)
	}
	postHTML := string(postHTMLBytes)
	if !strings.Contains(postHTML, `src="`+upResp.Media.URL+`"`) {
		t.Fatalf("expected original src intact in rendered post HTML")
	}
	if !strings.Contains(postHTML, upResp.Media.Variants[0].URL+` 400w`) ||
		!strings.Contains(postHTML, upResp.Media.Variants[1].URL+` 800w`) ||
		!strings.Contains(postHTML, upResp.Media.Variants[2].URL+` 1200w`) ||
		!strings.Contains(postHTML, upResp.Media.URL+` 1600w`) {
		t.Fatalf("expected render-time srcset with all variants in post HTML:\n%s", postHTML)
	}
	// OG meta tag keeps full-size URL.
	if !strings.Contains(postHTML, `property="og:image"`) || !strings.Contains(postHTML, upResp.Media.URL) {
		t.Fatalf("expected full-size og:image in post HTML")
	}

	// 6. Home / archive card uses the compact 400w thumbnail instead of the 1600w full image.
	homeResp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	homeHTMLBytes, err := io.ReadAll(homeResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := homeResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if homeResp.StatusCode != http.StatusOK {
		t.Fatalf("GET home status = %d", homeResp.StatusCode)
	}
	if !strings.Contains(string(homeHTMLBytes), upResp.Media.ThumbnailURL) {
		t.Fatalf("expected home post card to use 400w thumbnail %q", upResp.Media.ThumbnailURL)
	}
}

func TestBackupImportDoesNotDuplicateGeneratedThumbnailsE2E(t *testing.T) {
	// Source site with default optimizer ON (WebP + 3 responsive variants).
	_, srcCfg, srcDB, _ := setupStandardCoreTestServer(t, "")
	srcSite := content.NewSiteService(srcDB)
	srcMedia := media.NewService(srcDB, srcCfg.UploadsDir(), srcCfg.UploadMaxBytes)
	wireCoreModules(srcCfg, srcDB, srcSite, srcMedia, nil, nil)

	var srcAdminID string
	if err := srcDB.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&srcAdminID); err != nil {
		t.Fatal(err)
	}
	largeJPG := makeLargeTestJPEG(t, 1600, 800)
	orig, err := srcMedia.Upload("banner.jpg", bytes.NewReader(largeJPG), srcAdminID, "")
	if err != nil {
		t.Fatalf("source upload: %v", err)
	}
	if len(orig.Variants) != 3 {
		t.Fatalf("expected 3 generated variants in source site, got %d", len(orig.Variants))
	}

	zipPath := filepath.Join(t.TempDir(), "with-thumbs.zip")
	if _, err := backup.Create(context.Background(), srcCfg, srcDB, backup.CreateOptions{
		Components: []backup.Component{
			backup.ComponentContent,
			backup.ComponentSettings,
			backup.ComponentMediaMeta,
			backup.ComponentUploads,
		},
		OutputPath: zipPath,
	}); err != nil {
		t.Fatalf("backup.Create: %v", err)
	}

	// Destination site with default optimizer ON: import backup and verify exactly 1 media item + 3 working variants.
	_, dstCfg, dstDB, _ := setupStandardCoreTestServer(t, "")
	dstSite := content.NewSiteService(dstDB)
	dstMedia := media.NewService(dstDB, dstCfg.UploadsDir(), dstCfg.UploadMaxBytes)
	wireCoreModules(dstCfg, dstDB, dstSite, dstMedia, nil, nil)

	var dstAdminID string
	if err := dstDB.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&dstAdminID); err != nil {
		t.Fatal(err)
	}
	impRes, err := backup.ImportContentFromArchive(context.Background(), dstCfg, dstDB, dstMedia, zipPath, backup.ContentImportOptions{
		DefaultAuthorID: dstAdminID,
	})
	if err != nil {
		t.Fatalf("ImportContentFromArchive: %v", err)
	}
	if impRes.MediaImported != 1 {
		t.Fatalf("expected exactly 1 imported media item (thumbnails skipped), got %d (res=%+v)", impRes.MediaImported, impRes)
	}
	items, total, err := dstMedia.List("", "", 20, 0, "")
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("expected 1 media row in destination library, got total=%d len=%d err=%v", total, len(items), err)
	}
	if len(items[0].Variants) != 3 {
		t.Fatalf("expected 3 regenerated working variants, got %d: %+v", len(items[0].Variants), items[0].Variants)
	}
	for _, v := range items[0].Variants {
		vp := filepath.Join(dstCfg.UploadsDir(), filepath.FromSlash(v.Path))
		if _, err := os.Stat(vp); err != nil {
			t.Fatalf("regenerated variant missing on disk (%s): %v", vp, err)
		}
	}
}

func TestStandardModeS3ResponsiveSrcsetE2E(t *testing.T) {
	var mu sync.Mutex
	s3Objects := map[string][]byte{}
	fakeS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			s3Objects[r.URL.Path] = b
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			delete(s3Objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer fakeS3.Close()

	prevOverride := mediaStorageHTTPClientOverride
	mediaStorageHTTPClientOverride = fakeS3.Client()
	defer func() { mediaStorageHTTPClientOverride = prevOverride }()

	_, _, database, base := setupStandardCoreTestServer(t, "")
	client := newAdminTestClient(t, true)
	csrf := loginTestAdmin(t, client, base, "admin@example.com", "password12345")

	// Enable standard-mode S3/R2 storage with a CDN public_url.
	resp, err := client.PostForm(base+"/admin/settings/media/storage", url.Values{
		"_csrf_token":    {csrf},
		"storage_driver": {"s3"},
		"endpoint":       {fakeS3.URL},
		"region":         {"auto"},
		"bucket":         {"media-bucket"},
		"access_key":     {"AKIA-SRCSET"},
		"secret_key":     {"SECRET-SRCSET"},
		"public_url":     {"https://cdn.example.com"},
		"path_style":     {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save S3 storage status = %d", resp.StatusCode)
	}

	// Upload a 1600x800 JPEG via admin API -> offloaded as WebP + 3 variants to S3/R2.
	largeJPG := makeLargeTestJPEG(t, 1600, 800)
	code, upBody, _ := postMultipartForm(t, client, base+"/admin/api/media/upload", map[string]string{
		"_csrf_token": csrf,
	}, "file", "s3-hero.jpg", largeJPG)
	if code != http.StatusOK {
		t.Fatalf("S3 upload status = %d body=%s", code, upBody)
	}
	var upResp struct {
		OK    bool `json:"ok"`
		Media struct {
			ID           string `json:"id"`
			URL          string `json:"url"`
			CanonicalURL string `json:"canonical_url"`
			ThumbnailURL string `json:"thumbnail_url"`
			Variants     []struct {
				URL   string `json:"url"`
				Width int    `json:"width"`
			} `json:"variants"`
		} `json:"media"`
	}
	if err := json.Unmarshal([]byte(upBody), &upResp); err != nil {
		t.Fatalf("unmarshal S3 upload: %v (%s)", err, upBody)
	}
	if !upResp.OK || !strings.HasPrefix(upResp.Media.CanonicalURL, "https://cdn.example.com/uploads/") || len(upResp.Media.Variants) != 3 {
		t.Fatalf("unexpected S3 upload response: %+v", upResp)
	}

	// Create a published post using the S3 canonical URL + an unrelated external image.
	postSvc := content.NewPostService(database)
	var adminID string
	if err := database.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	bodyJSON := `{"type":"doc","content":[{"type":"image","attrs":{"src":"` + upResp.Media.CanonicalURL + `","alt":"S3 Hero"}},{"type":"image","attrs":{"src":"https://other.example.com/uploads/external.jpg","alt":"External"}}]}`
	p, err := postSvc.Create(content.PostInput{
		Title:     "S3 Responsive Post",
		Slug:      "s3-responsive-post",
		Body:      bodyJSON,
		PostType:  "post",
		Status:    "published",
		AuthorID:  adminID,
		OGImageID: upResp.Media.ID,
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}

	// Render post page and verify srcset & sizes are injected for the S3/R2 image, not the external image.
	postResp, err := http.Get(base + "/posts/" + p.Slug)
	if err != nil {
		t.Fatal(err)
	}
	postHTMLBytes, err := io.ReadAll(postResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := postResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	postHTML := string(postHTMLBytes)
	if !strings.Contains(postHTML, upResp.Media.Variants[0].URL+` 400w`) ||
		!strings.Contains(postHTML, upResp.Media.Variants[1].URL+` 800w`) ||
		!strings.Contains(postHTML, upResp.Media.Variants[2].URL+` 1200w`) ||
		!strings.Contains(postHTML, upResp.Media.CanonicalURL+` 1600w`) ||
		!strings.Contains(postHTML, `sizes="(max-width: 800px) 100vw, 800px"`) {
		t.Fatalf("expected standard-mode S3/R2 srcset & sizes in rendered post HTML:\n%s", postHTML)
	}
	if strings.Contains(postHTML, `external.jpg" srcset=`) {
		t.Fatalf("unrelated external image must not receive srcset:\n%s", postHTML)
	}

	// Home card should use the 400w S3/R2 thumbnail.
	homeResp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	homeHTMLBytes, err := io.ReadAll(homeResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := homeResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(homeHTMLBytes), upResp.Media.ThumbnailURL) {
		t.Fatalf("expected home card to use S3 400w thumbnail %q", upResp.Media.ThumbnailURL)
	}
}

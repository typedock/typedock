package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/content"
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

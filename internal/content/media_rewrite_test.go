package content

import (
	"strings"
	"testing"
)

func TestEnhanceMediaImagesInjectsSrcsetWithoutMutatingSrc(t *testing.T) {
	rawHTML := `<article>
<img src="/uploads/2027/01/hero.webp" alt="Hero">
<img src="/uploads/2027/01/already.webp" srcset="/uploads/2027/01/custom.webp 500w" alt="Custom">
<img src="https://external.example.com/photo.jpg" alt="Ext">
</article>`

	rels := ExtractUploadImagePaths(rawHTML, "", "")
	if len(rels) != 1 || rels[0] != "2027/01/hero.webp" {
		t.Fatalf("ExtractUploadImagePaths = %v, want [2027/01/hero.webp]", rels)
	}

	enhanced := EnhanceMediaImages(rawHTML, "", "", map[string]MediaImageMeta{
		"2027/01/hero.webp": {
			Width:  1600,
			Height: 900,
			Variants: []MediaImageVariant{
				{URL: "/uploads/2027/01/hero-400w.webp", Width: 400, Height: 225},
				{URL: "/uploads/2027/01/hero-800w.webp", Width: 800, Height: 450},
			},
		},
	})

	if !strings.Contains(enhanced, `src="/uploads/2027/01/hero.webp"`) {
		t.Fatalf("expected original src preserved, got:\n%s", enhanced)
	}
	wantSrcset := `srcset="/uploads/2027/01/hero-400w.webp 400w, /uploads/2027/01/hero-800w.webp 800w, /uploads/2027/01/hero.webp 1600w"`
	if !strings.Contains(enhanced, wantSrcset) {
		t.Fatalf("missing expected srcset %q in:\n%s", wantSrcset, enhanced)
	}
	if !strings.Contains(enhanced, `sizes="(max-width: 800px) 100vw, 800px"`) {
		t.Fatalf("missing sizes attribute in:\n%s", enhanced)
	}
	if !strings.Contains(enhanced, `width="1600"`) || !strings.Contains(enhanced, `height="900"`) || !strings.Contains(enhanced, `decoding="async"`) {
		t.Fatalf("missing width/height/decoding in:\n%s", enhanced)
	}
	if !strings.Contains(enhanced, `srcset="/uploads/2027/01/custom.webp 500w"`) {
		t.Fatalf("existing srcset must be preserved untouched:\n%s", enhanced)
	}
	if !strings.Contains(enhanced, `src="https://external.example.com/photo.jpg"`) {
		t.Fatalf("external image must be preserved untouched:\n%s", enhanced)
	}
}

func TestEnhanceMediaImagesWithBasePathAndCDN(t *testing.T) {
	// Subpath /blog
	subHTML := `<p><img src="/blog/uploads/2027/01/pic.jpg"></p>`
	rels := ExtractUploadImagePaths(subHTML, "", "/blog")
	if len(rels) != 1 || rels[0] != "2027/01/pic.jpg" {
		t.Fatalf("subpath ExtractUploadImagePaths = %v", rels)
	}

	// CDN MediaBaseURL
	cdnHTML := `<p><img src="https://cdn.example.com/uploads/2027/01/pic.webp"></p>`
	cdnRels := ExtractUploadImagePaths(cdnHTML, "https://cdn.example.com", "/blog")
	if len(cdnRels) != 1 || cdnRels[0] != "2027/01/pic.webp" {
		t.Fatalf("CDN ExtractUploadImagePaths = %v", cdnRels)
	}
	enhanced := EnhanceMediaImages(cdnHTML, "https://cdn.example.com", "/blog", map[string]MediaImageMeta{
		"2027/01/pic.webp": {
			Width:  1200,
			Height: 800,
			Variants: []MediaImageVariant{
				{URL: "https://cdn.example.com/uploads/2027/01/pic-400w.webp", Width: 400, Height: 267},
			},
		},
	})
	if !strings.Contains(enhanced, `srcset="https://cdn.example.com/uploads/2027/01/pic-400w.webp 400w, https://cdn.example.com/uploads/2027/01/pic.webp 1200w"`) {
		t.Fatalf("unexpected CDN enhanced HTML:\n%s", enhanced)
	}

	// Standard-mode S3/R2 remote URL when MediaBaseURL is empty: managed URL matches, unrelated external stays untouched.
	s3HTML := `<p><img src="https://r2.example.com/uploads/2027/01/s3id.webp"><img src="https://other.example.com/uploads/external.jpg"></p>`
	s3Refs := ExtractUploadImagePaths(s3HTML, "", "")
	if len(s3Refs) != 2 {
		t.Fatalf("expected both /uploads/ URLs extracted for DB verification, got %v", s3Refs)
	}
	s3Enhanced := EnhanceMediaImages(s3HTML, "", "", map[string]MediaImageMeta{
		"https://r2.example.com/uploads/2027/01/s3id.webp": {
			Width:  1600,
			Height: 800,
			Variants: []MediaImageVariant{
				{URL: "https://r2.example.com/uploads/2027/01/s3id-400w.webp", Width: 400, Height: 200},
			},
		},
	})
	if !strings.Contains(s3Enhanced, `srcset="https://r2.example.com/uploads/2027/01/s3id-400w.webp 400w, https://r2.example.com/uploads/2027/01/s3id.webp 1600w"`) {
		t.Fatalf("expected standard-mode S3/R2 srcset injected, got:\n%s", s3Enhanced)
	}
	if strings.Contains(s3Enhanced, `external.jpg" srcset=`) || !strings.Contains(s3Enhanced, `<img src="https://other.example.com/uploads/external.jpg">`) {
		t.Fatalf("unrelated external image must remain untouched:\n%s", s3Enhanced)
	}
}

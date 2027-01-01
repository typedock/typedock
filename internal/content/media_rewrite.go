package content

import (
	"bytes"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/typedock/typedock/internal/core"
)

// MediaImageVariant describes a generated responsive image size for render-time srcset injection.
type MediaImageVariant struct {
	URL    string
	Width  int
	Height int
}

// MediaImageMeta holds resolved dimensions and generated variants for a site-managed upload.
type MediaImageMeta struct {
	Width    int
	Height   int
	Variants []MediaImageVariant
}

// ExtractUploadImagePaths scans HTML for <img src="..."> elements referencing site-managed
// /uploads/... assets (skipping tags that already specify srcset) and returns deduplicated
// relative paths without the "/uploads/" prefix (e.g. "2027/01/<id>.webp").
func ExtractUploadImagePaths(rawHTML, mediaBaseURL, basePath string) []string {
	if rawHTML == "" || !strings.Contains(rawHTML, "/uploads/") {
		return nil
	}
	z := html.NewTokenizer(strings.NewReader(rawHTML))
	seen := make(map[string]struct{})
	var out []string
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		tok := z.Token()
		if !strings.EqualFold(tok.Data, "img") {
			continue
		}
		var src string
		hasSrcset := false
		for _, a := range tok.Attr {
			switch strings.ToLower(a.Key) {
			case "src":
				src = a.Val
			case "srcset":
				if strings.TrimSpace(a.Val) != "" {
					hasSrcset = true
				}
			}
		}
		if hasSrcset || src == "" {
			continue
		}
		if rel, ok := extractUploadRelPath(src, mediaBaseURL, basePath); ok {
			if _, dup := seen[rel]; !dup {
				seen[rel] = struct{}{}
				out = append(out, rel)
			}
		}
	}
	return out
}

// EnhanceMediaImages injects responsive srcset, sizes, width, height, and decoding="async"
// onto rendered <img> tags referencing site-managed uploads found in byRelPath.
// Stored <img src="..."> markup remains untouched so disabling optimization or removing
// thumbnails later never breaks published content.
func EnhanceMediaImages(rawHTML, mediaBaseURL, basePath string, byRelPath map[string]MediaImageMeta) string {
	if rawHTML == "" || len(byRelPath) == 0 || !strings.Contains(rawHTML, "/uploads/") {
		return rawHTML
	}
	z := html.NewTokenizer(strings.NewReader(rawHTML))
	var out bytes.Buffer
	out.Grow(len(rawHTML) + 128)
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		raw := append([]byte(nil), z.Raw()...)
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken {
			tok := z.Token()
			if strings.EqualFold(tok.Data, "img") {
				if enhanced, ok := enhanceImgToken(tok, mediaBaseURL, basePath, byRelPath); ok {
					out.WriteString(enhanced.String())
					continue
				}
			}
		}
		out.Write(raw)
	}
	return out.String()
}

func enhanceImgToken(tok html.Token, mediaBaseURL, basePath string, byRelPath map[string]MediaImageMeta) (html.Token, bool) {
	var (
		src         string
		hasSrcset   bool
		hasSizes    bool
		hasWidth    bool
		hasHeight   bool
		hasDecoding bool
	)
	for _, a := range tok.Attr {
		switch strings.ToLower(a.Key) {
		case "src":
			src = strings.TrimSpace(a.Val)
		case "srcset":
			hasSrcset = strings.TrimSpace(a.Val) != ""
		case "sizes":
			hasSizes = strings.TrimSpace(a.Val) != ""
		case "width":
			hasWidth = strings.TrimSpace(a.Val) != ""
		case "height":
			hasHeight = strings.TrimSpace(a.Val) != ""
		case "decoding":
			hasDecoding = strings.TrimSpace(a.Val) != ""
		}
	}
	if src == "" {
		return tok, false
	}
	rel, ok := extractUploadRelPath(src, mediaBaseURL, basePath)
	if !ok {
		return tok, false
	}
	meta, ok := byRelPath[rel]
	if !ok {
		return tok, false
	}

	changed := false
	if !hasSrcset && len(meta.Variants) > 0 {
		parts := make([]string, 0, len(meta.Variants)+1)
		maxVariantW := 0
		for _, v := range meta.Variants {
			if strings.TrimSpace(v.URL) == "" || v.Width <= 0 {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s %dw", v.URL, v.Width))
			if v.Width > maxVariantW {
				maxVariantW = v.Width
			}
		}
		if len(parts) > 0 {
			if meta.Width > maxVariantW {
				parts = append(parts, fmt.Sprintf("%s %dw", src, meta.Width))
			}
			tok.Attr = append(tok.Attr, html.Attribute{Key: "srcset", Val: strings.Join(parts, ", ")})
			changed = true
			if !hasSizes {
				tok.Attr = append(tok.Attr, html.Attribute{Key: "sizes", Val: "(max-width: 800px) 100vw, 800px"})
			}
		}
	}
	if !hasWidth && !hasHeight && meta.Width > 0 && meta.Height > 0 {
		tok.Attr = append(tok.Attr,
			html.Attribute{Key: "width", Val: strconv.Itoa(meta.Width)},
			html.Attribute{Key: "height", Val: strconv.Itoa(meta.Height)},
		)
		changed = true
	}
	if !hasDecoding && changed {
		tok.Attr = append(tok.Attr, html.Attribute{Key: "decoding", Val: "async"})
	}
	return tok, changed
}

func extractUploadRelPath(rawSrc, mediaBaseURL, basePath string) (string, bool) {
	v := strings.TrimSpace(rawSrc)
	if v == "" {
		return "", false
	}
	// Strip query/fragment if present (e.g. ?v=...)
	if parsed, err := url.Parse(v); err == nil && (parsed.RawQuery != "" || parsed.Fragment != "") {
		parsed.RawQuery = ""
		parsed.Fragment = ""
		v = parsed.String()
	}

	if base := strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/"); base != "" && strings.HasPrefix(v, base+"/uploads/") {
		rel := strings.TrimPrefix(v, base+"/uploads/")
		if rel != "" && !strings.Contains(rel, "..") {
			return rel, true
		}
		return "", false
	}
	if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		// Support standard-mode S3/R2 public URLs (e.g. https://cdn.example.com/uploads/2027/01/<id>.webp).
		// Unrelated external URLs are filtered out during exact DB path matching in FindByRelPaths.
		if parsed, err := url.Parse(v); err == nil && strings.Contains(parsed.Path, "/uploads/") && !strings.Contains(parsed.Path, "..") {
			return v, true
		}
		return "", false
	}
	if strings.HasPrefix(v, "//") {
		return "", false
	}
	bp := core.NormalizeBasePath(basePath)
	if bp != "" && strings.HasPrefix(v, bp+"/uploads/") {
		v = strings.TrimPrefix(v, bp)
	}
	if !strings.HasPrefix(v, "/uploads/") {
		return "", false
	}
	rel := strings.TrimPrefix(v, "/uploads/")
	if rel == "" || strings.Contains(rel, "..") {
		return "", false
	}
	return rel, true
}

// RewriteMediaURLs rewrites site-managed relative media URLs ("/uploads/...") inside rendered HTML
// attributes (src, href, poster, srcset) using mediaBaseURL (when configured) or basePath.
// External URLs and non-upload paths are preserved untouched.
func RewriteMediaURLs(rawHTML, mediaBaseURL, basePath string) string {
	if rawHTML == "" || (strings.TrimSpace(mediaBaseURL) == "" && core.NormalizeBasePath(basePath) == "") {
		return rawHTML
	}
	if !strings.Contains(rawHTML, "/uploads/") {
		return rawHTML
	}
	z := html.NewTokenizer(strings.NewReader(rawHTML))
	var out bytes.Buffer
	out.Grow(len(rawHTML) + 64)
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		raw := append([]byte(nil), z.Raw()...)
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken {
			tok := z.Token()
			changed := false
			for i := range tok.Attr {
				key := strings.ToLower(tok.Attr[i].Key)
				switch key {
				case "src", "href", "poster":
					if rewritten, ok := rewriteSingleUploadURL(tok.Attr[i].Val, mediaBaseURL, basePath); ok {
						tok.Attr[i].Val = rewritten
						changed = true
					}
				case "srcset":
					if rewritten, ok := rewriteSrcsetUploadURLs(tok.Attr[i].Val, mediaBaseURL, basePath); ok {
						tok.Attr[i].Val = rewritten
						changed = true
					}
				}
			}
			if changed {
				out.WriteString(tok.String())
				continue
			}
		}
		out.Write(raw)
	}
	return out.String()
}

func rewriteSingleUploadURL(raw, mediaBaseURL, basePath string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || strings.HasPrefix(v, "//") {
		return raw, false
	}
	bp := core.NormalizeBasePath(basePath)
	rel := v
	if bp != "" && strings.HasPrefix(rel, bp+"/uploads/") {
		rel = strings.TrimPrefix(rel, bp)
	}
	if !strings.HasPrefix(rel, "/uploads/") {
		return raw, false
	}
	resolved := core.MediaPublicURL(mediaBaseURL, basePath, rel)
	if resolved == raw {
		return raw, false
	}
	return resolved, true
}

func rewriteSrcsetUploadURLs(srcset, mediaBaseURL, basePath string) (string, bool) {
	parts := strings.Split(srcset, ",")
	changed := false
	for i, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		if rewritten, ok := rewriteSingleUploadURL(fields[0], mediaBaseURL, basePath); ok {
			fields[0] = rewritten
			parts[i] = strings.Join(fields, " ")
			changed = true
		}
	}
	if !changed {
		return srcset, false
	}
	return strings.Join(parts, ", "), true
}

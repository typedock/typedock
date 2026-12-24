package content

import (
	"bytes"
	"strings"

	"golang.org/x/net/html"

	"github.com/typedock/typedock/internal/core"
)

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

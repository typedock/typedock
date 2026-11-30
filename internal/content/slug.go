package content

import (
	"net/url"
	"strings"
	"unicode"
)

// Slugify produces a clean URL slug preserving Unicode letters/digits (e.g. Japanese) and hyphens.
func Slugify(text string, fallback string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	var b strings.Builder
	lastDash := false
	for _, r := range text {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || unicode.IsSpace(r):
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return fallback
	}
	return out
}

// SlugifyHeading matches TypeDock's TiptapRenderer::slugifyHeading so TOC links match heading IDs.
func SlugifyHeading(text string) string {
	return Slugify(text, "section")
}

// EncodeSlugPath percent-encodes each path segment of a slug while keeping '/' separators.
func EncodeSlugPath(slug string) string {
	slug = strings.Trim(slug, "/")
	if slug == "" {
		return ""
	}
	parts := strings.Split(slug, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

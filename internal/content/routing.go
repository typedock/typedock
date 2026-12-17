package content

import (
	"strings"
)

const (
	PermalinkModeArchive  = "archive"
	PermalinkModeCategory = "category"
)

// NormalizePermalinkMode returns a supported post permalink mode ("archive" or "category").
func NormalizePermalinkMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case PermalinkModeCategory:
		return PermalinkModeCategory
	default:
		return PermalinkModeArchive
	}
}

var reservedRootSlugs = map[string]bool{
	"admin":                  true,
	"api":                    true,
	"plugins":                true,
	"themes":                 true,
	"uploads":                true,
	"search":                 true,
	"category":               true,
	"tag":                    true,
	"author":                 true,
	"sources":                true,
	"page":                   true,
	"feed":                   true,
	"robots.txt":             true,
	"llms.txt":               true,
	"sitemap.xml":            true,
	"sitemap-posts.xml":      true,
	"sitemap-pages.xml":      true,
	"sitemap-taxonomies.xml": true,
	"healthz":                true,
}

// IsReservedRootSlug reports whether the first path segment of slugOrPath collides with a system route.
func IsReservedRootSlug(slugOrPath string) bool {
	trimmed := strings.Trim(strings.TrimSpace(slugOrPath), "/")
	if trimmed == "" {
		return false
	}
	first := strings.ToLower(strings.SplitN(trimmed, "/", 2)[0])
	return reservedRootSlugs[first]
}

// SlugifyPath slugifies each '/' separated segment while preserving hierarchy (e.g. "Company / About Us" -> "company/about-us").
func SlugifyPath(raw, fallback string) string {
	raw = strings.Trim(strings.TrimSpace(raw), "/")
	if raw == "" {
		return fallback
	}
	parts := strings.Split(raw, "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		seg := Slugify(part, "")
		if seg != "" {
			clean = append(clean, seg)
		}
	}
	if len(clean) == 0 {
		return fallback
	}
	return strings.Join(clean, "/")
}

// PostPublicPath returns the canonical root-relative URL path for a post or static page.
func PostPublicPath(p *Post, info SiteInfo) string {
	if p == nil {
		return "/"
	}
	if p.PostType == "page" {
		if info.HomeMode == "page" && info.HomePageID != "" && p.ID == info.HomePageID {
			return "/"
		}
		return "/" + EncodeSlugPath(p.Slug)
	}
	if NormalizePermalinkMode(info.PostPermalinkMode) == PermalinkModeCategory && len(p.Categories) > 0 && p.Categories[0] != nil && p.Categories[0].Slug != "" {
		return "/" + EncodeSlugPath(p.Categories[0].Slug) + "/" + EncodeSlugPath(p.Slug)
	}
	archiveSlug := strings.Trim(info.PostsArchiveSlug, "/")
	if archiveSlug == "" {
		archiveSlug = "posts"
	}
	return "/" + EncodeSlugPath(archiveSlug) + "/" + EncodeSlugPath(p.Slug)
}

// CategoryPublicPath returns the canonical root-relative URL path for a category archive.
func CategoryPublicPath(catSlug string, info SiteInfo) string {
	if NormalizePermalinkMode(info.PostPermalinkMode) == PermalinkModeCategory {
		return "/" + EncodeSlugPath(catSlug)
	}
	return "/category/" + EncodeSlugPath(catSlug)
}

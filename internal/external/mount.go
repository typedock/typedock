package external

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// reservedFirstSegments lists URL path prefixes reserved by TypeDock core routes.
var reservedFirstSegments = map[string]bool{
	"admin":                  true,
	"api":                    true,
	"themes":                 true,
	"uploads":                true,
	"plugins":                true,
	"embeds":                 true,
	"e":                      true,
	"search":                 true,
	"category":               true,
	"tag":                    true,
	"author":                 true,
	"page":                   true,
	"feed":                   true,
	"feed.xml":               true,
	"rss.xml":                true,
	"sitemap":                true,
	"sitemap.xml":            true,
	"sitemap-posts.xml":      true,
	"sitemap-pages.xml":      true,
	"sitemap-taxonomies.xml": true,
	"sitemap-sources.xml":    true,
	"robots.txt":             true,
	"llms.txt":               true,
	"healthz":                true,
	"favicon.ico":            true,
	"favicon.svg":            true,
	"posts":                  true,
}

// NormalizeMountPath cleans and validates the syntax of a source mount path.
// An empty string is valid and represents a component-only source (no public pages).
// Non-empty values are returned with a leading "/" and without a trailing "/".
func NormalizeMountPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, "?#\\") {
		return "", errors.New("mount path must not contain query strings, fragments, or backslashes")
	}
	if len(s) > 200 {
		return "", errors.New("mount path is too long (max 200 characters)")
	}
	trimmed := strings.Trim(s, "/")
	if trimmed == "" {
		return "", errors.New(`mount path cannot be root "/"`)
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) > 6 {
		return "", errors.New("mount path has too many segments (max 6)")
	}
	clean := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			return "", errors.New("mount path must not contain empty segments")
		}
		if seg == "." || seg == ".." {
			return "", errors.New("mount path must not contain dot segments")
		}
		for _, r := range seg {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return "", errors.New("mount path must not contain whitespace or control characters")
			}
		}
		if strings.ContainsAny(seg, `<>"`+"{}|^%") {
			return "", fmt.Errorf("mount path segment %q contains invalid characters", seg)
		}
		clean = append(clean, seg)
	}
	return "/" + strings.Join(clean, "/"), nil
}

// ValidateMountPath validates a normalized mount path against TypeDock's reserved routes
// and the site's configured posts archive slug (if any).
func ValidateMountPath(mountPath, postsArchiveSlug string) error {
	if mountPath == "" {
		return nil
	}
	norm, err := NormalizeMountPath(mountPath)
	if err != nil {
		return err
	}
	trimmed := strings.TrimPrefix(norm, "/")
	parts := strings.Split(trimmed, "/")
	first := strings.ToLower(parts[0])
	if reservedFirstSegments[first] {
		return fmt.Errorf("mount path %q conflicts with reserved route /%s", norm, first)
	}
	if pas := strings.ToLower(strings.Trim(strings.TrimSpace(postsArchiveSlug), "/")); pas != "" {
		if strings.ToLower(trimmed) == pas || strings.HasPrefix(strings.ToLower(trimmed), pas+"/") {
			return fmt.Errorf("mount path %q conflicts with posts archive route /%s", norm, pas)
		}
	}
	return nil
}

// SanitizeItemPath normalizes an item's relative path within a mounted source
// (e.g. "/getting-started/install/" -> "getting-started/install").
// Returns "" for root/index items or invalid traversal paths.
func SanitizeItemPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.Trim(s, "/")
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "/")
	clean := make([]string, 0, len(parts))
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		clean = append(clean, seg)
	}
	return strings.Join(clean, "/")
}

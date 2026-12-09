package core

import "strings"

// FirstNonEmpty returns the first value that is not blank, or "".
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// NullIfBlank returns nil for a blank string so it is stored as SQL NULL, and s otherwise.
func NullIfBlank(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// IsLocalPath reports whether p is a same-origin absolute path such as "/admin".
// Protocol-relative "//host" and "/\host" (which browsers treat as "//host") are rejected,
// so the result is safe to use as a redirect target or a site-relative link.
func IsLocalPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.HasPrefix(p, `/\`)
}

// SanitizeLinkURL keeps http(s) URLs and same-origin paths (see IsLocalPath) and returns ""
// for anything else (javascript:, protocol-relative URLs, bare words).
func SanitizeLinkURL(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || IsLocalPath(s) {
		return s
	}
	return ""
}

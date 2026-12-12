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
// Protocol-relative "//host", "/\host", control characters (tabs/CR/LF that browsers
// strip before URL normalization), and backslashes are rejected so the result is safe
// to use as a redirect target or a site-relative link.
func IsLocalPath(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f || p[i] == '\\' {
			return false
		}
	}
	return !strings.HasPrefix(p, "//")
}

// SanitizeLinkURL keeps http(s) URLs and same-origin paths (see IsLocalPath) and returns ""
// for anything else (javascript:, data:, protocol-relative URLs, control-char obfuscation, bare words).
func SanitizeLinkURL(raw string) string {
	s := SanitizeSafeURL(raw, false)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || IsLocalPath(s) {
		return s
	}
	return ""
}

package core

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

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

// CapitalizeFirst uppercases the first Unicode rune of s without splitting multi-byte UTF-8 sequences.
func CapitalizeFirst(s string) string {
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

// HumanizeKey turns a slash/hyphen/underscore-delimited key (such as an external source group key)
// into a display label, capitalizing the first Unicode rune of each word safely for UTF-8 text.
func HumanizeKey(key string) string {
	parts := strings.Split(strings.Trim(key, "/"), "/")
	last := parts[len(parts)-1]
	last = strings.ReplaceAll(strings.ReplaceAll(last, "-", " "), "_", " ")
	words := strings.Fields(last)
	for i, w := range words {
		words[i] = CapitalizeFirst(w)
	}
	return strings.Join(words, " ")
}

// TruncateUTF8Bytes truncates s to at most maxBytes bytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	lastValid := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		lastValid = i
	}
	return s[:lastValid]
}

// NormalizeSearchQuery trims, collapses whitespace, lowercases, and rune-truncates
// a public search keyword to the supported maximum length.
func NormalizeSearchQuery(raw string) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	s = strings.ToLower(s)
	runes := []rune(s)
	const maxSearchQueryRunes = 100
	if len(runes) > maxSearchQueryRunes {
		runes = runes[:maxSearchQueryRunes]
	}
	return strings.TrimSpace(string(runes))
}

// SearchQueryValid reports whether a normalized non-empty search keyword meets
// the minimum length rules (1+ rune for multibyte text, 2+ for ASCII-only).
func SearchQueryValid(q string) bool {
	if q == "" {
		return false
	}
	runes := []rune(q)
	if len(runes) == 0 {
		return false
	}
	for _, r := range runes {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return len(runes) >= 2
}

// KWICSnippet builds a plain-text Keyword-in-Context snippet around the first
// occurrence of query (case-insensitive, UTF-8 rune safe). If query is absent,
// it returns the leading before+after runes.
func KWICSnippet(text, query string, before, after int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if clean == "" {
		return ""
	}
	if before < 0 {
		before = 40
	}
	if after < 0 {
		after = 100
	}
	runes := []rune(clean)
	limit := before + after
	if limit <= 0 {
		limit = 140
	}
	truncated := func(start, end int) string {
		if start < 0 {
			start = 0
		}
		if end > len(runes) {
			end = len(runes)
		}
		if start >= end {
			return ""
		}
		out := string(runes[start:end])
		if start > 0 {
			out = "..." + out
		}
		if end < len(runes) {
			out += "..."
		}
		return strings.TrimSpace(out)
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return truncated(0, limit)
	}
	lowered := make([]rune, len(runes))
	for i, r := range runes {
		lowered[i] = unicode.ToLower(r)
	}
	needle := []rune(strings.ToLower(q))
	pos := -1
	if len(needle) > 0 && len(needle) <= len(lowered) {
		for i := 0; i+len(needle) <= len(lowered); i++ {
			matched := true
			for j := range needle {
				if lowered[i+j] != needle[j] {
					matched = false
					break
				}
			}
			if matched {
				pos = i
				break
			}
		}
	}
	if pos < 0 {
		return truncated(0, limit)
	}
	start := pos - before
	end := pos + len(needle) + after
	return truncated(start, end)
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

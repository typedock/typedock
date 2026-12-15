package core

import (
	"testing"
	"unicode/utf8"
)

func TestIsLocalPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/":                true,
		"/admin/dashboard": true,
		"":                 false,
		"admin":            false,
		"//evil.example":   false,
		`/\evil.example`:   false,
		"https://x.test/":  false,
	} {
		if got := IsLocalPath(p); got != want {
			t.Errorf("IsLocalPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestSanitizeLinkURL(t *testing.T) {
	for in, want := range map[string]string{
		" https://example.com/a ": "https://example.com/a",
		"http://example.com":      "http://example.com",
		"/about":                  "/about",
		"//evil.example/x":        "",
		`/\evil.example`:          "",
		"javascript:alert(1)":     "",
		"":                        "",
	} {
		if got := SanitizeLinkURL(in); got != want {
			t.Errorf("SanitizeLinkURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFirstNonEmptyAndNullIfBlank(t *testing.T) {
	if got := FirstNonEmpty("", "  ", "a", "b"); got != "a" {
		t.Fatalf("FirstNonEmpty = %q", got)
	}
	if NullIfBlank(" ") != nil || NullIfBlank("x") != "x" {
		t.Fatal("NullIfBlank mismatch")
	}
}

func TestCapitalizeFirstAndHumanizeKeyUTF8(t *testing.T) {
	capCases := map[string]string{
		"":            "",
		"engineering": "Engineering",
		"開発":          "開発",
		"über":        "Über",
		"go開発":        "Go開発",
	}
	for in, want := range capCases {
		got := CapitalizeFirst(in)
		if got != want || !utf8.ValidString(got) {
			t.Errorf("CapitalizeFirst(%q) = %q (valid=%v), want %q", in, got, utf8.ValidString(got), want)
		}
	}

	humanCases := map[string]string{
		"開発":                     "開発",
		"jobs/開発":                "開発",
		"frontend-dev":           "Frontend Dev",
		"backend_開発":             "Backend 開発",
		"プロダクト-デザイン":             "プロダクト デザイン",
		"/docs/getting_started/": "Getting Started",
	}
	for in, want := range humanCases {
		got := HumanizeKey(in)
		if got != want || !utf8.ValidString(got) {
			t.Errorf("HumanizeKey(%q) = %q (valid=%v), want %q", in, got, utf8.ValidString(got), want)
		}
	}
}

func TestTruncateUTF8Bytes(t *testing.T) {
	cases := []struct {
		in       string
		maxBytes int
		want     string
	}{
		{"あいう", 0, ""},
		{"あいう", 2, ""},
		{"あいう", 3, "あ"},
		{"あいう", 4, "あ"},
		{"あいう", 5, "あ"},
		{"あいう", 6, "あい"},
		{"あいう", 8, "あい"},
		{"あいう", 9, "あいう"},
		{"あいう", 100, "あいう"},
		{"a開発b", 4, "a開"},
		{"a開発b", 3, "a"},
		{"🚀開発", 3, ""},
		{"🚀開発", 4, "🚀"},
		{"🚀開発", 6, "🚀"},
		{"🚀開発", 7, "🚀開"},
	}
	for _, tc := range cases {
		got := TruncateUTF8Bytes(tc.in, tc.maxBytes)
		if got != tc.want || len(got) > tc.maxBytes || !utf8.ValidString(got) {
			t.Errorf("TruncateUTF8Bytes(%q, %d) = %q (bytes=%d, valid=%v), want %q",
				tc.in, tc.maxBytes, got, len(got), utf8.ValidString(got), tc.want)
		}
	}
}

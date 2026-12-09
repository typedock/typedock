package core

import "testing"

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

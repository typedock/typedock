package admin

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestPhase1AdminSanitizersAndScriptJSON(t *testing.T) {
	// core.SanitizeLinkURL must reject protocol-relative URLs and unsafe schemes.
	cases := []struct {
		in   string
		want string
	}{
		{"https://example.com/post", "https://example.com/post"},
		{"http://example.com/post", "http://example.com/post"},
		{"/docs/install", "/docs/install"},
		{"//evil.com/phish", ""},
		{"javascript:alert(1)", ""},
		{"data:text/html,<script>alert(1)</script>", ""},
	}
	for _, tc := range cases {
		if got := core.SanitizeLinkURL(tc.in); got != tc.want {
			t.Errorf("core.SanitizeLinkURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// resolveRelURL must reject javascript:/data: schemes.
	base, _ := url.Parse("https://example.com/blog/post")
	if got := resolveRelURL(base, "javascript:alert(1)"); got != "" {
		t.Errorf("resolveRelURL allowed javascript scheme: %q", got)
	}
	if got := resolveRelURL(base, "data:image/svg+xml,<svg/>"); got != "" {
		t.Errorf("resolveRelURL allowed data scheme: %q", got)
	}
	if got := resolveRelURL(base, "/img/og.png"); got != "https://example.com/img/og.png" {
		t.Errorf("resolveRelURL relative path = %q", got)
	}

	// safeScriptJSON must escape </script> sequences and remain valid JSON.
	rawPayload := "</script><script>alert(1)</script>\u2028\u2029"
	out := safeScriptJSON(map[string]string{"desc": rawPayload})
	if strings.Contains(strings.ToLower(out), "</script>") {
		t.Errorf("safeScriptJSON failed to escape closing script tag: %s", out)
	}
	if strings.Contains(out, "\u2028") || strings.Contains(out, "\u2029") {
		t.Errorf("safeScriptJSON left raw Unicode line separator in output: %s", out)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("safeScriptJSON produced invalid JSON: %v (%s)", err, out)
	}
	if decoded["desc"] != rawPayload {
		t.Errorf("round-trip mismatch: got %q, want %q", decoded["desc"], rawPayload)
	}
}

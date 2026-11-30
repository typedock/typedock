package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/typedock/typedock/internal/content"
)

func TestDetectLocaleFromAcceptLanguage(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"", "en"},
		{"en-US,en;q=0.9", "en"},
		{"ja-JP,ja;q=0.9,en-US;q=0.8,en;q=0.7", "ja"},
		{"fr-FR,fr;q=0.9,de;q=0.8", "en"},
		{"fr-FR,fr;q=0.9,ja;q=0.5", "ja"},
		{"en;q=0.7,ja;q=0.9", "ja"},
		{"ja;q=0,en;q=0.5", "en"},
		{"*", "en"},
	}

	for _, tc := range cases {
		if got := detectLocaleFromAcceptLanguage(tc.header); got != tc.want {
			t.Errorf("detectLocaleFromAcceptLanguage(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}

func TestResolveAdminLocalePrecedence(t *testing.T) {
	// 1. Default auto + no Accept-Language => en
	req := httptest.NewRequest(http.MethodGet, "/admin/install", nil)
	if got := resolveAdminLocale(req, content.SiteInfo{AdminLocale: "auto"}); got != "en" {
		t.Fatalf("expected en default, got %q", got)
	}

	// 2. Auto + Japanese browser => ja
	req = httptest.NewRequest(http.MethodGet, "/admin/install", nil)
	req.Header.Set("Accept-Language", "ja-JP,ja;q=0.9,en;q=0.8")
	if got := resolveAdminLocale(req, content.SiteInfo{AdminLocale: "auto"}); got != "ja" {
		t.Fatalf("expected ja from Accept-Language, got %q", got)
	}

	// 3. Explicit site.admin_locale overrides Accept-Language
	if got := resolveAdminLocale(req, content.SiteInfo{AdminLocale: "en"}); got != "en" {
		t.Fatalf("expected explicit site.admin_locale=en to win, got %q", got)
	}

	// 4. Explicit cookie overrides site.admin_locale
	req.AddCookie(&http.Cookie{Name: adminLocaleCookieName, Value: "ja"})
	if got := resolveAdminLocale(req, content.SiteInfo{AdminLocale: "en"}); got != "ja" {
		t.Fatalf("expected cookie=ja to win over site setting, got %q", got)
	}

	// 5. Explicit ?lang= query overrides cookie
	reqQ := httptest.NewRequest(http.MethodGet, "/admin/install?lang=en", nil)
	reqQ.AddCookie(&http.Cookie{Name: adminLocaleCookieName, Value: "ja"})
	if got := resolveAdminLocale(reqQ, content.SiteInfo{AdminLocale: "ja"}); got != "en" {
		t.Fatalf("expected ?lang=en to win, got %q", got)
	}
}

func TestInstallTranslationsComplete(t *testing.T) {
	enDict := adminTranslations["en"]
	for _, opt := range SupportedAdminLocales {
		dict, ok := adminTranslations[opt.Code]
		if !ok {
			t.Fatalf("missing translation dictionary for supported locale %q", opt.Code)
		}
		for key := range enDict {
			if _, exists := dict[key]; !exists {
				t.Errorf("locale %q missing translation key %q", opt.Code, key)
			}
		}
	}
}

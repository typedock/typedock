package native

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/plugin"
)

func TestRedirectWithMsgEscapesText(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/admin/plugins/backup/_frame/create", nil)
	text := "open a&b #1: 100% done+"
	redirectWithMsg(rec, req, "/admin/plugins/backup/_frame/", "err", text)

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := loc.Query().Get("err"); got != text {
		t.Fatalf("err round-trip = %q, want %q (Location %q)", got, text, rec.Header().Get("Location"))
	}
}

// TestNativePluginIndexRendersRedirectFlashes visits each native plugin's settings page
// with ?err= and ?msg= and checks that the matching banner is shown. A redirectWithMsg
// that uses a param the index page does not read would fail this (as image-optimizer
// did after 7b0c4c2, when bulk-optimize errors switched to ?err= but handleIndex only
// read ?msg=).
func TestNativePluginIndexRendersRedirectFlashes(t *testing.T) {
	mgr, _, _, _, _ := setupNativeTestEnv(t)

	plugins := []plugin.NativePlugin{
		NewBackupPlugin(),
		NewCloudStoragePlugin(),
		NewImageOptimizerPlugin(),
		NewWordPressImportPlugin(),
	}
	if got, want := len(plugins), len(nativePluginsWithRedirects()); got != want {
		t.Fatalf("tested %d plugins, but %d files call redirectWithMsg; add the missing plugin to this table", got, want)
	}

	for _, p := range plugins {
		slug := p.Manifest().Slug
		t.Run(slug, func(t *testing.T) {
			mgr.RegisterNative(p)
			if err := mgr.Enable(slug); err != nil {
				t.Fatalf("Enable %s: %v", slug, err)
			}
			index := indexHandler(p)
			notice := `failed: a&b <c> 100%`
			for _, kind := range []string{"err", "msg"} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/admin/plugins/"+slug+"/_frame/?"+kind+"="+url.QueryEscape(notice), nil)
				index(rec, req)
				class := "ok"
				if kind == "err" {
					class = "err"
				}
				want := `<div class="` + class + `">` + html.EscapeString(notice) + `</div>`
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("%s index did not render the %s flash; want %s in:\n%s", slug, kind, want, rec.Body.String())
				}
			}
		})
	}
}

func indexHandler(p plugin.NativePlugin) http.HandlerFunc {
	switch v := p.(type) {
	case *BackupPlugin:
		return v.handleIndex
	case *CloudStoragePlugin:
		return v.handleIndex
	case *ImageOptimizerPlugin:
		return v.handleIndex
	case *WordPressImportPlugin:
		return v.handleIndex
	default:
		return func(http.ResponseWriter, *http.Request) {}
	}
}

// nativePluginsWithRedirects returns source files in this package that call redirectWithMsg.
func nativePluginsWithRedirects() []string {
	matches, err := filepath.Glob("*.go")
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range matches {
		if strings.HasSuffix(name, "_test.go") || name == "redirect.go" {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		if strings.Contains(string(b), "redirectWithMsg(") {
			out = append(out, name)
		}
	}
	return out
}

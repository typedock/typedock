package native

import (
	"net/http/httptest"
	"net/url"
	"testing"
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

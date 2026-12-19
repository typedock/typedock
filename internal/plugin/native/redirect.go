package native

import (
	"html"
	"net/http"
	"net/url"

	"github.com/typedock/typedock/internal/i18n"
)

// redirectWithMsg sends the browser back to a native plugin admin frame with a flash message
// in the query string (kind is "msg" or "err"). The text is query-escaped here, so callers pass
// plain text; never build "?msg="+text by hand.
func redirectWithMsg(w http.ResponseWriter, r *http.Request, base, kind, text string) {
	http.Redirect(w, r, base+"?"+kind+"="+url.QueryEscape(text), http.StatusFound)
}

// adminLabel returns escaped text for the bundled plugin's admin markup.
func adminLabel(r *http.Request) func(key, fallback string) string {
	translator := i18n.FromContext(r.Context())
	return func(key, fallback string) string {
		text := translator.Text(key, nil)
		if text == key {
			text = fallback
		}
		return html.EscapeString(text)
	}
}

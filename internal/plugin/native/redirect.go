package native

import (
	"net/http"
	"net/url"
)

// redirectWithMsg sends the browser back to a native plugin admin frame with a flash message
// in the query string (kind is "msg" or "err"). The text is query-escaped here, so callers pass
// plain text; never build "?msg="+text by hand.
func redirectWithMsg(w http.ResponseWriter, r *http.Request, base, kind, text string) {
	http.Redirect(w, r, base+"?"+kind+"="+url.QueryEscape(text), http.StatusFound)
}

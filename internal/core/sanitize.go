package core

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"

	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var cssCloseStyleRe = regexp.MustCompile(`(?i)</\s*style`)
var cssDangerousURLRe = regexp.MustCompile(`(?i)expression\s*\(|javascript\s*:|vbscript\s*:|@import`)
var safeClassTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// stripControlChars removes ASCII C0/DEL control characters (including tabs/CR/LF)
// that browsers strip during URL parsing before checking schemes.
func stripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// SanitizeSafeURL validates a URL against a strict scheme allowlist.
// Allowed:
//   - http:// and https:// URLs with non-empty host
//   - mailto: URLs when allowMailto is true
//   - Same-origin relative paths (/path, #fragment, ?query) — rejecting protocol-relative //host and /\host
//
// Returns "" for javascript:, data:, vbscript:, file:, control-character obfuscation, or malformed URLs.
func SanitizeSafeURL(raw string, allowMailto bool) string {
	cleaned := strings.TrimSpace(stripControlChars(raw))
	if cleaned == "" {
		return ""
	}
	// Reject backslashes before scheme or path prefix (browsers normalize \ to /)
	if strings.HasPrefix(cleaned, "//") || strings.HasPrefix(cleaned, `/\`) || strings.HasPrefix(cleaned, `\`) {
		return ""
	}
	if strings.HasPrefix(cleaned, "#") || strings.HasPrefix(cleaned, "?") {
		return cleaned
	}
	if strings.HasPrefix(cleaned, "/") {
		if !IsLocalPath(cleaned) {
			return ""
		}
		return cleaned
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https":
		if u.Host == "" {
			return ""
		}
		return cleaned
	case "mailto":
		if allowMailto {
			return cleaned
		}
		return ""
	case "":
		// Relative path without leading slash (e.g. "posts/hello"):
		// ensure there is no colon before the first slash/query/hash that a browser might treat as a scheme.
		firstDelim := strings.IndexAny(cleaned, "/?#")
		prefix := cleaned
		if firstDelim >= 0 {
			prefix = cleaned[:firstDelim]
		}
		if strings.Contains(prefix, ":") || strings.Contains(cleaned, `\`) {
			return ""
		}
		return cleaned
	default:
		return ""
	}
}

// SanitizeCSS prevents </style> breakout and legacy expression()/javascript: injections
// when embedding user/theme CSS inside a <style> tag.
func SanitizeCSS(raw string) string {
	if raw == "" {
		return ""
	}
	s := strings.ReplaceAll(raw, "\x00", "")
	s = cssCloseStyleRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "<", "")
	return s
}

// SanitizeCSSValue sanitizes a single CSS custom property value (e.g. color, font-family, size).
func SanitizeCSSValue(raw string) string {
	s := strings.TrimSpace(stripControlChars(raw))
	if s == "" {
		return ""
	}
	if cssCloseStyleRe.MatchString(s) || cssDangerousURLRe.MatchString(s) {
		return ""
	}
	if strings.ContainsAny(s, "<>{};") {
		return ""
	}
	return s
}

var allowedHTMLTags = map[string]bool{
	"p": true, "br": true, "hr": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true,
	"blockquote": true, "pre": true, "code": true,
	"strong": true, "b": true, "em": true, "i": true, "u": true, "s": true,
	"del": true, "ins": true, "sub": true, "sup": true, "mark": true, "small": true,
	"span": true, "div": true, "section": true, "article": true,
	"a": true, "img": true, "figure": true, "figcaption": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true,
	"tr": true, "th": true, "td": true, "caption": true,
	"dl": true, "dt": true, "dd": true, "abbr": true, "time": true,
}

var dropSubtreeTags = map[string]bool{
	"script": true, "style": true, "iframe": true, "object": true, "embed": true,
	"applet": true, "svg": true, "math": true, "form": true, "input": true,
	"button": true, "select": true, "textarea": true, "meta": true, "link": true,
	"base": true, "template": true, "noscript": true, "title": true, "head": true,
}

// SanitizeHTML parses HTML into an AST using golang.org/x/net/html and outputs only
// allowlisted semantic tags and safe attributes, completely eliminating script/event/URL XSS.
func SanitizeHTML(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	nodes, err := xhtml.ParseFragment(strings.NewReader(raw), &xhtml.Node{
		Type:     xhtml.ElementNode,
		Data:     "div",
		DataAtom: atom.Div,
	})
	if err != nil {
		return xhtml.EscapeString(raw)
	}
	var out bytes.Buffer
	for _, n := range nodes {
		writeSanitizedNode(&out, n, false, nil)
	}
	return strings.TrimSpace(out.String())
}

// SanitizeEmbedHTML sanitizes oEmbed / embed HTML for safe rendering in article preview and public pages.
// It permits only <iframe> elements whose src is an https:// URL on an allowed host (if allowedHosts is
// non-empty, or any https:// host if allowedHosts is nil/empty) with safe attributes, plus safe semantic
// fallback markup (blockquote, p, a, etc.). All <script>, event handlers, and unsafe URLs are stripped.
func SanitizeEmbedHTML(raw string, allowedHosts []string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	nodes, err := xhtml.ParseFragment(strings.NewReader(raw), &xhtml.Node{
		Type:     xhtml.ElementNode,
		Data:     "div",
		DataAtom: atom.Div,
	})
	if err != nil {
		return ""
	}
	var out bytes.Buffer
	for _, n := range nodes {
		writeSanitizedNode(&out, n, true, allowedHosts)
	}
	return strings.TrimSpace(out.String())
}

func isHostAllowed(host string, allowedHosts []string) bool {
	if len(allowedHosts) == 0 {
		return true
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	for _, entry := range allowedHosts {
		e := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(entry), "."))
		if e == "" {
			continue
		}
		if h == e || strings.HasSuffix(h, "."+e) {
			return true
		}
	}
	return false
}

func sanitizeClassAttr(val string) string {
	var kept []string
	for _, tok := range strings.Fields(val) {
		if safeClassTokenRe.MatchString(tok) {
			kept = append(kept, tok)
		}
	}
	return strings.Join(kept, " ")
}

func isVoidElement(tag string) bool {
	switch tag {
	case "br", "hr", "img":
		return true
	default:
		return false
	}
}

func writeSanitizedNode(out *bytes.Buffer, n *xhtml.Node, allowIframe bool, allowedHosts []string) {
	switch n.Type {
	case xhtml.TextNode:
		out.WriteString(xhtml.EscapeString(n.Data))
	case xhtml.ElementNode:
		tag := strings.ToLower(n.Data)
		if allowIframe && tag == "iframe" {
			writeSafeIframe(out, n, allowedHosts)
			return
		}
		if dropSubtreeTags[tag] {
			return
		}
		if !allowedHTMLTags[tag] {
			// Unwrap unknown container tags (render their sanitized children)
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				writeSanitizedNode(out, c, allowIframe, allowedHosts)
			}
			return
		}

		out.WriteByte('<')
		out.WriteString(tag)
		hasTargetBlank := false
		for _, a := range n.Attr {
			if a.Namespace != "" {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(a.Key))
			if strings.HasPrefix(k, "on") || k == "style" || k == "srcdoc" {
				continue
			}
			v := strings.TrimSpace(a.Val)
			switch k {
			case "href":
				if tag != "a" {
					continue
				}
				safe := SanitizeSafeURL(v, true)
				if safe == "" {
					continue
				}
				writeAttr(out, "href", safe)
			case "src":
				if tag != "img" {
					continue
				}
				safe := SanitizeSafeURL(v, false)
				if safe == "" {
					continue
				}
				writeAttr(out, "src", safe)
			case "alt", "title", "datetime", "lang":
				writeAttr(out, k, v)
			case "width", "height", "colspan", "rowspan":
				if isSafeDimension(v) {
					writeAttr(out, k, v)
				}
			case "loading":
				if tag == "img" && (v == "lazy" || v == "eager") {
					writeAttr(out, "loading", v)
				}
			case "target":
				if tag == "a" && v == "_blank" {
					hasTargetBlank = true
					writeAttr(out, "target", "_blank")
				}
			case "class":
				if cls := sanitizeClassAttr(v); cls != "" {
					writeAttr(out, "class", cls)
				}
			}
		}
		if tag == "a" && hasTargetBlank {
			writeAttr(out, "rel", "noopener noreferrer")
		}
		out.WriteByte('>')
		if isVoidElement(tag) {
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeSanitizedNode(out, c, allowIframe, allowedHosts)
		}
		out.WriteString("</")
		out.WriteString(tag)
		out.WriteByte('>')
	case xhtml.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeSanitizedNode(out, c, allowIframe, allowedHosts)
		}
	}
}

func writeSafeIframe(out *bytes.Buffer, n *xhtml.Node, allowedHosts []string) {
	var safeSrc string
	attrs := make(map[string]string)
	for _, a := range n.Attr {
		if a.Namespace != "" {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(a.Key))
		v := strings.TrimSpace(a.Val)
		switch k {
		case "src":
			cleaned := SanitizeSafeURL(v, false)
			if cleaned == "" {
				continue
			}
			u, err := url.Parse(cleaned)
			if err != nil || strings.ToLower(u.Scheme) != "https" {
				continue
			}
			if !isHostAllowed(u.Hostname(), allowedHosts) {
				continue
			}
			safeSrc = cleaned
		case "title":
			attrs["title"] = v
		case "width", "height":
			if isSafeDimension(v) {
				attrs[k] = v
			}
		case "allowfullscreen":
			attrs["allowfullscreen"] = ""
		case "frameborder":
			if v == "0" || v == "1" {
				attrs["frameborder"] = v
			}
		case "allow":
			if len(v) <= 200 && !strings.ContainsAny(v, "<>\"'`") {
				attrs["allow"] = v
			}
		}
	}
	if safeSrc == "" {
		return
	}
	out.WriteString("<iframe")
	writeAttr(out, "src", safeSrc)
	for _, k := range []string{"title", "width", "height", "frameborder", "allow"} {
		if v, ok := attrs[k]; ok && v != "" {
			writeAttr(out, k, v)
		}
	}
	writeAttr(out, "loading", "lazy")
	writeAttr(out, "referrerpolicy", "strict-origin-when-cross-origin")
	writeAttr(out, "sandbox", "allow-scripts allow-same-origin allow-popups allow-presentation")
	if _, ok := attrs["allowfullscreen"]; ok {
		out.WriteString(" allowfullscreen")
	}
	out.WriteString("></iframe>")
}

func writeAttr(out *bytes.Buffer, key, val string) {
	out.WriteByte(' ')
	out.WriteString(key)
	out.WriteString(`="`)
	out.WriteString(xhtml.EscapeString(val))
	out.WriteByte('"')
}

func isSafeDimension(v string) bool {
	if v == "" || len(v) > 10 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && c != '%' {
			return false
		}
	}
	return true
}

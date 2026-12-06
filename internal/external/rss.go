package external

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/content"
)

// --- Core Provider: RSS 2.0 / Atom 1.0 / YouTube / Media RSS ---

type rssProvider struct{}

func (p rssProvider) Info() ProviderInfo {
	return ProviderInfo{
		Key:         "rss",
		Label:       "RSS / Atom / YouTube Feed",
		Description: "Fetches RSS 2.0, Atom 1.0, RDF, or YouTube channel feeds with thumbnail extraction and HTML sanitization.",
		Mode:        ModeCollection,
		ConfigSchema: []FieldSchema{
			{
				Key:         "url",
				Label:       "Feed URL",
				Type:        "url",
				Required:    true,
				Placeholder: "https://example.com/feed.xml",
				Help:        "RSS 2.0, Atom 1.0, or YouTube feed URL.",
			},
		},
		CredentialSchema: []FieldSchema{
			{
				Key:         "bearer_token",
				Label:       "Bearer Token",
				Type:        "password",
				Placeholder: "Optional token for authenticated feeds",
			},
		},
	}
}

func (p rssProvider) FetchList(ctx *ProviderContext, q QueryParams) (*ListResult, error) {
	feedURL := strings.TrimSpace(ctx.Config["url"])
	if feedURL == "" {
		feedURL = strings.TrimSpace(ctx.Config["feed_url"])
	}
	if feedURL == "" {
		feedURL = strings.TrimSpace(ctx.Config["endpoint"])
	}
	if feedURL == "" {
		return nil, fmt.Errorf("rss requires config.url")
	}

	headers := map[string]string{}
	if tok := ctx.Credentials["bearer_token"]; tok != "" {
		headers["Authorization"] = bearerIfSet(tok)
	} else if tok := ctx.Credentials["token"]; tok != "" {
		headers["Authorization"] = bearerIfSet(tok)
	}

	resp, err := ctx.Fetch(FetchRequest{
		URL:     feedURL,
		Accept:  "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8",
		Headers: headers,
	})
	if err != nil {
		return nil, err
	}
	items, err := parseFeedXML(resp.Body, 0)
	if err != nil {
		return nil, err
	}
	return &ListResult{
		Items:   items,
		Total:   len(items),
		Page:    1,
		PerPage: len(items),
		HasMore: false,
	}, nil
}

func (p rssProvider) FetchDetail(ctx *ProviderContext, itemPath string) (*Item, error) {
	res, err := p.FetchList(ctx, QueryParams{})
	if err != nil {
		return nil, err
	}
	clean := SanitizeItemPath(itemPath)
	for i := range res.Items {
		if res.Items[i].EffectivePath() == clean || res.Items[i].Slug == clean || res.Items[i].ID == clean {
			return &res.Items[i], nil
		}
	}
	return nil, nil
}

type rawFeedEntry struct {
	id               string
	videoID          string
	title            string
	link             string
	fallbackLink     string
	author           string
	published        string
	updated          string
	summary          string
	description      string
	mediaDescription string
	contentHTML      string
	mediaGroupThumb  string
	mediaThumb       string
	mediaContentImg  string
	enclosureImg     string
	itunesImg        string
	categories       []string
}

// parseFeedXML parses RSS 2.0, Atom 1.0 (including YouTube feeds), and RSS 1.0/RDF feeds
// using the standard library encoding/xml decoder with namespace-resilient local-name matching.
func parseFeedXML(raw []byte, limit int) ([]Item, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty feed response")
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}

	var (
		rootSeen   string
		entries    []rawFeedEntry
		inEntry    bool
		entryTag   string
		entryDepth int
		cur        rawFeedEntry
		pathStack  []string
		textBuf    strings.Builder
	)

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if len(entries) > 0 {
				break
			}
			return nil, fmt.Errorf("parse feed xml: %w", err)
		}

		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if rootSeen == "" {
				rootSeen = local
				if rootSeen != "rss" && rootSeen != "feed" && rootSeen != "rdf" {
					return nil, fmt.Errorf("unsupported feed root element <%s>", t.Name.Local)
				}
			}

			if !inEntry && (local == "item" || local == "entry") {
				inEntry = true
				entryTag = local
				entryDepth = 1
				cur = rawFeedEntry{}
				pathStack = nil
				textBuf.Reset()
				continue
			}

			if !inEntry {
				continue
			}

			entryDepth++
			pathStack = append(pathStack, local)
			textBuf.Reset()

			parent := ""
			if len(pathStack) >= 2 {
				parent = pathStack[len(pathStack)-2]
			}

			switch local {
			case "link":
				if href := attrVal(t.Attr, "href"); href != "" {
					rel := strings.ToLower(attrVal(t.Attr, "rel"))
					typ := strings.ToLower(attrVal(t.Attr, "type"))
					if rel == "" || rel == "alternate" {
						if cur.link == "" || strings.Contains(typ, "html") {
							cur.link = href
						}
					} else if cur.fallbackLink == "" {
						cur.fallbackLink = href
					}
				}
			case "category":
				if term := attrVal(t.Attr, "term"); term != "" {
					cur.categories = appendUniqueString(cur.categories, term)
				}
			case "thumbnail":
				if u := safeHTTPURL(attrVal(t.Attr, "url")); u != "" {
					if parent == "group" {
						if cur.mediaGroupThumb == "" {
							cur.mediaGroupThumb = u
						}
					} else if cur.mediaThumb == "" {
						cur.mediaThumb = u
					}
				}
			case "content":
				// media:content image attribute (distinct from Atom <content> body text)
				if u := safeHTTPURL(attrVal(t.Attr, "url")); u != "" {
					medium := strings.ToLower(attrVal(t.Attr, "medium"))
					typ := strings.ToLower(attrVal(t.Attr, "type"))
					if cur.mediaContentImg == "" && (medium == "image" || strings.HasPrefix(typ, "image/") || looksLikeImageURL(u)) {
						cur.mediaContentImg = u
					}
				}
			case "enclosure":
				if u := safeHTTPURL(attrVal(t.Attr, "url")); u != "" {
					typ := strings.ToLower(attrVal(t.Attr, "type"))
					if cur.enclosureImg == "" && (strings.HasPrefix(typ, "image/") || looksLikeImageURL(u)) {
						cur.enclosureImg = u
					}
				}
			case "image":
				// itunes:image href="..."
				if u := safeHTTPURL(attrVal(t.Attr, "href")); u != "" && cur.itunesImg == "" {
					cur.itunesImg = u
				}
			}

		case xml.CharData:
			if inEntry && len(pathStack) > 0 {
				textBuf.Write(t)
			}

		case xml.EndElement:
			if !inEntry {
				continue
			}
			local := strings.ToLower(t.Name.Local)
			entryDepth--

			if entryDepth <= 0 && local == entryTag {
				entries = append(entries, cur)
				inEntry = false
				pathStack = nil
				textBuf.Reset()
				if limit > 0 && len(entries) >= limit {
					goto done
				}
				continue
			}

			if len(pathStack) > 0 {
				parent := ""
				if len(pathStack) >= 2 {
					parent = pathStack[len(pathStack)-2]
				}
				val := strings.TrimSpace(textBuf.String())
				if val != "" {
					assignFeedField(&cur, local, parent, t.Name.Space, val)
				}
				pathStack = pathStack[:len(pathStack)-1]
			}
			textBuf.Reset()
		}
	}

done:
	if rootSeen == "" {
		return nil, fmt.Errorf("invalid feed xml: no root element found")
	}

	usedSlugs := make(map[string]int, len(entries))
	items := make([]Item, 0, len(entries))
	for i, e := range entries {
		items = append(items, normalizeFeedEntry(e, i, usedSlugs))
	}
	return items, nil
}

func appendUniqueString(list []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return list
	}
	for _, existing := range list {
		if strings.EqualFold(existing, val) {
			return list
		}
	}
	return append(list, val)
}

func assignFeedField(cur *rawFeedEntry, local, parent, space, val string) {
	isMedia := parent == "group" || strings.Contains(strings.ToLower(space), "mrss") || strings.Contains(strings.ToLower(space), "media")
	switch local {
	case "title":
		if cur.title == "" || !isMedia {
			cur.title = val
		}
	case "guid", "id":
		if cur.id == "" {
			cur.id = val
		}
	case "videoid":
		if cur.videoID == "" {
			cur.videoID = val
		}
	case "link":
		if cur.link == "" {
			cur.link = val
		}
	case "creator":
		if cur.author == "" {
			cur.author = val
		}
	case "name":
		if parent == "author" && cur.author == "" {
			cur.author = val
		}
	case "author":
		if cur.author == "" {
			cur.author = val
		}
	case "pubdate", "published", "date":
		if cur.published == "" {
			cur.published = val
		}
	case "updated":
		if cur.updated == "" {
			cur.updated = val
		}
	case "summary":
		if cur.summary == "" {
			cur.summary = val
		}
	case "description":
		if isMedia {
			if cur.mediaDescription == "" {
				cur.mediaDescription = val
			}
		} else if cur.description == "" {
			cur.description = val
		}
	case "encoded", "content":
		if cur.contentHTML == "" {
			cur.contentHTML = val
		}
	case "category":
		cur.categories = appendUniqueString(cur.categories, val)
	}
}

func normalizeFeedEntry(e rawFeedEntry, idx int, usedSlugs map[string]int) Item {
	title := strings.TrimSpace(html.UnescapeString(e.title))

	itemURL := safeHTTPURL(e.link)
	if itemURL == "" {
		itemURL = safeHTTPURL(e.fallbackLink)
	}
	if itemURL == "" && e.videoID != "" {
		itemURL = "https://www.youtube.com/watch?v=" + url.QueryEscape(e.videoID)
	}

	id := strings.TrimSpace(e.videoID)
	if id == "" {
		id = strings.TrimSpace(e.id)
	}
	if id == "" {
		id = itemURL
	}
	if id == "" {
		id = strconv.Itoa(idx + 1)
	}

	slugBase := ""
	if e.videoID != "" {
		slugBase = content.Slugify(e.videoID, "item-"+strconv.Itoa(idx+1))
	} else {
		fallback := "item-" + shortStableHash(id)
		slugBase = content.Slugify(title, fallback)
	}
	slug := slugBase
	if count := usedSlugs[slugBase]; count > 0 {
		slug = slugBase + "-" + strconv.Itoa(count+1)
	}
	usedSlugs[slugBase]++

	published := normalizeFeedDate(e.published)
	updated := normalizeFeedDate(e.updated)
	if published == "" {
		published = updated
	}

	// Choose best body source
	rawBody := e.contentHTML
	if rawBody == "" {
		rawBody = e.description
	}
	if rawBody == "" {
		rawBody = e.summary
	}
	if rawBody == "" {
		rawBody = e.mediaDescription
	}

	// Extract image in priority order
	imageURL := firstNonEmpty(
		e.mediaGroupThumb,
		e.mediaThumb,
		e.mediaContentImg,
		e.enclosureImg,
		e.itunesImg,
		extractFirstImgSrc(e.contentHTML),
		extractFirstImgSrc(e.description),
		extractFirstImgSrc(e.summary),
	)

	// Build clean plain-text excerpt
	excerptSource := firstNonEmpty(e.mediaDescription, e.summary, e.description, e.contentHTML)
	excerpt := truncateText(collapseWhitespace(stripBasicTags(excerptSource)), 180)

	// Build safe BodyHTML (escape plain text like YouTube descriptions; strip dangerous tags from HTML)
	bodyHTML := ""
	if rawBody != "" {
		if strings.Contains(rawBody, "<") && strings.Contains(rawBody, ">") {
			bodyHTML = sanitizeFeedHTML(rawBody)
		} else {
			bodyHTML = plainTextToParagraphs(rawBody)
		}
	}

	return Item{
		ID:          id,
		Slug:        slug,
		Path:        slug,
		Title:       title,
		Excerpt:     excerpt,
		BodyHTML:    bodyHTML,
		URL:         itemURL,
		Author:      strings.TrimSpace(html.UnescapeString(e.author)),
		PublishedAt: published,
		UpdatedAt:   updated,
		ImageURL:    imageURL,
		Tags:        e.categories,
	}
}

func attrVal(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if strings.EqualFold(a.Name.Local, name) {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func safeHTTPURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

func looksLikeImageURL(u string) bool {
	lu := strings.ToLower(u)
	if idx := strings.IndexAny(lu, "?#"); idx >= 0 {
		lu = lu[:idx]
	}
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif"} {
		if strings.HasSuffix(lu, ext) {
			return true
		}
	}
	return false
}

var (
	reImgSrc       = regexp.MustCompile(`(?is)<img\b[^>]*\bsrc\s*=\s*(?:"([^"]+)"|'([^']+)'|([^\s"'=<>` + "`" + `]+))`)
	reDangerousTag = regexp.MustCompile(`(?is)<\s*(script|iframe|object|embed|style|form)\b[^>]*>.*?<\s*/\s*(script|iframe|object|embed|style|form)\s*>`)
	reDangerousSgl = regexp.MustCompile(`(?is)<\s*(script|iframe|object|embed|style|form)\b[^>]*/?\s*>`)
	reEventAttr    = regexp.MustCompile(`(?is)\s+on[a-z]+\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)`)
	reJSProto      = regexp.MustCompile(`(?is)(href|src)\s*=\s*(?:"\s*javascript:[^"]*"|'\s*javascript:[^']*')`)
)

func extractFirstImgSrc(htmlStr string) string {
	if htmlStr == "" {
		return ""
	}
	m := reImgSrc.FindStringSubmatch(htmlStr)
	if len(m) == 0 {
		return ""
	}
	for _, cand := range m[1:] {
		if cand != "" {
			return safeHTTPURL(html.UnescapeString(cand))
		}
	}
	return ""
}

func sanitizeFeedHTML(s string) string {
	s = reDangerousTag.ReplaceAllString(s, "")
	s = reDangerousSgl.ReplaceAllString(s, "")
	s = reEventAttr.ReplaceAllString(s, "")
	s = reJSProto.ReplaceAllString(s, `$1="#"`)
	return strings.TrimSpace(s)
}

func plainTextToParagraphs(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	parts := strings.Split(strings.TrimSpace(s), "\n\n")
	var b strings.Builder
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		escaped := html.EscapeString(p)
		escaped = strings.ReplaceAll(escaped, "\n", "<br>")
		b.WriteString("<p>")
		b.WriteString(escaped)
		b.WriteString("</p>\n")
	}
	return strings.TrimSpace(b.String())
}

func normalizeFeedDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2 Jan 2006 15:04:05 -0700",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return raw
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func shortStableHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

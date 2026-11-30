package external

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"

	"github.com/typedock/typedock/internal/content"
)

// Item is a normalized read-only content item fetched from any external source provider.
type Item struct {
	ID          string         `json:"id"`
	Slug        string         `json:"slug"`
	Title       string         `json:"title"`
	Excerpt     string         `json:"excerpt"`
	BodyHTML    string         `json:"body_html"`
	URL         string         `json:"url"`
	Author      string         `json:"author"`
	PublishedAt string         `json:"published_at"`
	ImageURL    string         `json:"image_url"`
	Raw         map[string]any `json:"raw,omitempty"`
}

// Provider fetches normalized lists and single detail items from an external API.
type Provider interface {
	FetchList(client *http.Client, cfg, creds, mapping map[string]string, limit int) ([]Item, error)
	FetchDetail(client *http.Client, cfg, creds, mapping map[string]string, itemSlug string) (*Item, error)
}

var builtinProviders = map[string]Provider{
	"generic_json":   genericJSONProvider{},
	"wordpress_rest": wordpressRESTProvider{},
	"github_issues":  githubIssuesProvider{},
	"github_docs":    githubDocsProvider{},
	"contentful":     contentfulProvider{},
}

// SupportedProviders returns the list of built-in external source provider keys.
func SupportedProviders() []string {
	return []string{"generic_json", "wordpress_rest", "github_issues", "github_docs", "contentful"}
}

func doJSONGet(client *http.Client, rawURL string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "TypeDock-ExternalSource/1.0")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream status %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	return body, nil
}

func renderMarkdownHTML(md string) string {
	var buf bytes.Buffer
	if err := goldmark.Convert([]byte(md), &buf); err != nil {
		return "<p>" + html.EscapeString(md) + "</p>"
	}
	return buf.String()
}

func lookupDotPath(v any, dotPath string) any {
	if dotPath == "" {
		return v
	}
	cur := v
	for _, seg := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[seg]
	}
	return cur
}

func strFromMap(m map[string]any, key, fallbackKey string) string {
	if key != "" {
		if v := lookupDotPath(m, key); v != nil {
			return fmt.Sprint(v)
		}
	}
	if fallbackKey != "" {
		if v := lookupDotPath(m, fallbackKey); v != nil {
			return fmt.Sprint(v)
		}
	}
	return ""
}

// --- 1. Generic JSON Provider ---

type genericJSONProvider struct{}

func (p genericJSONProvider) authHeaders(cfg, creds map[string]string) map[string]string {
	h := map[string]string{}
	if tok := creds["bearer_token"]; tok != "" {
		h["Authorization"] = "Bearer " + tok
	} else if tok := creds["api_key"]; tok != "" {
		hdrName := cfg["api_key_header"]
		if hdrName == "" {
			hdrName = "X-API-Key"
		}
		h[hdrName] = tok
	}
	return h
}

func (p genericJSONProvider) FetchList(client *http.Client, cfg, creds, mapping map[string]string, limit int) ([]Item, error) {
	endpoint := strings.TrimSpace(cfg["endpoint"])
	if endpoint == "" {
		return nil, fmt.Errorf("generic_json requires config.endpoint")
	}
	raw, err := doJSONGet(client, endpoint, p.authHeaders(cfg, creds))
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse json: %w", err)
	}
	listAny := lookupDotPath(parsed, cfg["items_path"])
	arr, ok := listAny.([]any)
	if !ok {
		return nil, fmt.Errorf("json response at path %q is not an array", cfg["items_path"])
	}
	items := make([]Item, 0, len(arr))
	for i, el := range arr {
		if limit > 0 && len(items) >= limit {
			break
		}
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		id := strFromMap(m, mapping["id"], "id")
		if id == "" {
			id = strconv.Itoa(i + 1)
		}
		title := strFromMap(m, mapping["title"], "title")
		slug := strFromMap(m, mapping["slug"], "slug")
		if slug == "" {
			slug = content.Slugify(title, id)
		}
		body := strFromMap(m, mapping["body"], "body")
		if body != "" && !strings.Contains(body, "<p>") && !strings.Contains(body, "<div") {
			body = renderMarkdownHTML(body)
		}
		items = append(items, Item{
			ID:          id,
			Slug:        slug,
			Title:       title,
			Excerpt:     strFromMap(m, mapping["excerpt"], "excerpt"),
			BodyHTML:    body,
			URL:         strFromMap(m, mapping["url"], "url"),
			Author:      strFromMap(m, mapping["author"], "author"),
			PublishedAt: strFromMap(m, mapping["published_at"], "published_at"),
			ImageURL:    strFromMap(m, mapping["image_url"], "image_url"),
			Raw:         m,
		})
	}
	return items, nil
}

func (p genericJSONProvider) FetchDetail(client *http.Client, cfg, creds, mapping map[string]string, itemSlug string) (*Item, error) {
	items, err := p.FetchList(client, cfg, creds, mapping, 100)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Slug == itemSlug || items[i].ID == itemSlug {
			return &items[i], nil
		}
	}
	return nil, nil
}

// --- 2. WordPress REST API Provider ---

type wordpressRESTProvider struct{}

type wpRendered struct {
	Rendered string `json:"rendered"`
}

type wpPostDTO struct {
	ID      int        `json:"id"`
	Slug    string     `json:"slug"`
	Link    string     `json:"link"`
	DateGMT string     `json:"date_gmt"`
	Title   wpRendered `json:"title"`
	Excerpt wpRendered `json:"excerpt"`
	Content wpRendered `json:"content"`
}

func (p wordpressRESTProvider) FetchList(client *http.Client, cfg, creds, mapping map[string]string, limit int) ([]Item, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg["base_url"]), "/")
	if base == "" {
		return nil, fmt.Errorf("wordpress_rest requires config.base_url")
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	u := fmt.Sprintf("%s/wp-json/wp/v2/posts?per_page=%d", base, limit)
	raw, err := doJSONGet(client, u, map[string]string{"Authorization": bearerIfSet(creds["bearer_token"])})
	if err != nil {
		return nil, err
	}
	var dtos []wpPostDTO
	if err := json.Unmarshal(raw, &dtos); err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(dtos))
	for _, d := range dtos {
		out = append(out, Item{
			ID:          strconv.Itoa(d.ID),
			Slug:        d.Slug,
			Title:       html.UnescapeString(d.Title.Rendered),
			Excerpt:     stripBasicTags(d.Excerpt.Rendered),
			BodyHTML:    d.Content.Rendered,
			URL:         d.Link,
			PublishedAt: d.DateGMT,
		})
	}
	return out, nil
}

func (p wordpressRESTProvider) FetchDetail(client *http.Client, cfg, creds, mapping map[string]string, itemSlug string) (*Item, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg["base_url"]), "/")
	if base == "" {
		return nil, fmt.Errorf("wordpress_rest requires config.base_url")
	}
	u := fmt.Sprintf("%s/wp-json/wp/v2/posts?slug=%s", base, url.QueryEscape(itemSlug))
	raw, err := doJSONGet(client, u, map[string]string{"Authorization": bearerIfSet(creds["bearer_token"])})
	if err != nil {
		return nil, err
	}
	var dtos []wpPostDTO
	if err := json.Unmarshal(raw, &dtos); err != nil || len(dtos) == 0 {
		return nil, err
	}
	d := dtos[0]
	return &Item{
		ID:          strconv.Itoa(d.ID),
		Slug:        d.Slug,
		Title:       html.UnescapeString(d.Title.Rendered),
		Excerpt:     stripBasicTags(d.Excerpt.Rendered),
		BodyHTML:    d.Content.Rendered,
		URL:         d.Link,
		PublishedAt: d.DateGMT,
	}, nil
}

// --- 3. GitHub Issues Provider ---

type githubIssuesProvider struct{}

func (p githubIssuesProvider) apiBase(cfg map[string]string) string {
	if b := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/"); b != "" {
		return b
	}
	return "https://api.github.com"
}

func (p githubIssuesProvider) FetchList(client *http.Client, cfg, creds, mapping map[string]string, limit int) ([]Item, error) {
	repo := strings.Trim(strings.TrimSpace(cfg["repo"]), "/")
	if repo == "" {
		return nil, fmt.Errorf("github_issues requires config.repo (owner/repo)")
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(limit))
	if st := cfg["state"]; st != "" {
		q.Set("state", st)
	}
	if lbl := cfg["labels"]; lbl != "" {
		q.Set("labels", lbl)
	}
	u := fmt.Sprintf("%s/repos/%s/issues?%s", p.apiBase(cfg), repo, q.Encode())
	raw, err := doJSONGet(client, u, map[string]string{"Authorization": bearerIfSet(creds["token"])})
	if err != nil {
		return nil, err
	}
	var issues []struct {
		Number    int    `json:"number"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		HTMLURL   string `json:"html_url"`
		CreatedAt string `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		PullRequest any `json:"pull_request"`
	}
	if err := json.Unmarshal(raw, &issues); err != nil {
		return nil, err
	}
	var out []Item
	for _, iss := range issues {
		if iss.PullRequest != nil {
			continue
		}
		out = append(out, Item{
			ID:          strconv.Itoa(iss.Number),
			Slug:        strconv.Itoa(iss.Number),
			Title:       iss.Title,
			Excerpt:     truncateText(iss.Body, 160),
			BodyHTML:    renderMarkdownHTML(iss.Body),
			URL:         iss.HTMLURL,
			Author:      iss.User.Login,
			PublishedAt: iss.CreatedAt,
		})
	}
	return out, nil
}

func (p githubIssuesProvider) FetchDetail(client *http.Client, cfg, creds, mapping map[string]string, itemSlug string) (*Item, error) {
	items, err := p.FetchList(client, cfg, creds, mapping, 50)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Slug == itemSlug || items[i].ID == itemSlug {
			return &items[i], nil
		}
	}
	return nil, nil
}

// --- 4. GitHub Docs (Markdown files in a repo directory) ---

type githubDocsProvider struct{}

func (p githubDocsProvider) apiBase(cfg map[string]string) string {
	if b := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/"); b != "" {
		return b
	}
	return "https://api.github.com"
}

func (p githubDocsProvider) FetchList(client *http.Client, cfg, creds, mapping map[string]string, limit int) ([]Item, error) {
	repo := strings.Trim(strings.TrimSpace(cfg["repo"]), "/")
	if repo == "" {
		return nil, fmt.Errorf("github_docs requires config.repo (owner/repo)")
	}
	dirPath := strings.Trim(strings.TrimSpace(cfg["path"]), "/")
	if dirPath == "" {
		dirPath = "docs"
	}
	u := fmt.Sprintf("%s/repos/%s/contents/%s", p.apiBase(cfg), repo, dirPath)
	raw, err := doJSONGet(client, u, map[string]string{"Authorization": bearerIfSet(creds["token"])})
	if err != nil {
		return nil, err
	}
	var entries []struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		Type    string `json:"type"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	var out []Item
	for _, e := range entries {
		if e.Type != "file" || !strings.HasSuffix(strings.ToLower(e.Name), ".md") {
			continue
		}
		slug := strings.TrimSuffix(e.Name, ".md")
		title := strings.ReplaceAll(strings.ReplaceAll(slug, "-", " "), "_", " ")
		out = append(out, Item{
			ID:    e.Path,
			Slug:  slug,
			Title: title,
			URL:   e.HTMLURL,
		})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (p githubDocsProvider) FetchDetail(client *http.Client, cfg, creds, mapping map[string]string, itemSlug string) (*Item, error) {
	repo := strings.Trim(strings.TrimSpace(cfg["repo"]), "/")
	dirPath := strings.Trim(strings.TrimSpace(cfg["path"]), "/")
	if dirPath == "" {
		dirPath = "docs"
	}
	filePath := dirPath + "/" + strings.TrimSuffix(itemSlug, ".md") + ".md"
	u := fmt.Sprintf("%s/repos/%s/contents/%s", p.apiBase(cfg), repo, filePath)
	raw, err := doJSONGet(client, u, map[string]string{"Authorization": bearerIfSet(creds["token"])})
	if err != nil {
		return nil, err
	}
	var fileDTO struct {
		Name     string `json:"name"`
		Path     string `json:"path"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		HTMLURL  string `json:"html_url"`
	}
	if err := json.Unmarshal(raw, &fileDTO); err != nil {
		return nil, err
	}
	mdText := fileDTO.Content
	if fileDTO.Encoding == "base64" {
		if dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(fileDTO.Content, "\n", "")); err == nil {
			mdText = string(dec)
		}
	}
	slug := strings.TrimSuffix(fileDTO.Name, ".md")
	return &Item{
		ID:       fileDTO.Path,
		Slug:     slug,
		Title:    strings.ReplaceAll(slug, "-", " "),
		BodyHTML: renderMarkdownHTML(mdText),
		URL:      fileDTO.HTMLURL,
	}, nil
}

// --- 5. Contentful Delivery API Provider ---

type contentfulProvider struct{}

func (p contentfulProvider) FetchList(client *http.Client, cfg, creds, mapping map[string]string, limit int) ([]Item, error) {
	spaceID := strings.TrimSpace(cfg["space_id"])
	if spaceID == "" {
		return nil, fmt.Errorf("contentful requires config.space_id")
	}
	env := strings.TrimSpace(cfg["environment"])
	if env == "" {
		env = "master"
	}
	base := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/")
	if base == "" {
		base = "https://cdn.contentful.com"
	}
	q := url.Values{}
	if ct := cfg["content_type"]; ct != "" {
		q.Set("content_type", ct)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	u := fmt.Sprintf("%s/spaces/%s/environments/%s/entries?%s", base, url.PathEscape(spaceID), url.PathEscape(env), q.Encode())
	raw, err := doJSONGet(client, u, map[string]string{"Authorization": bearerIfSet(creds["access_token"])})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items []struct {
			Sys struct {
				ID        string `json:"id"`
				CreatedAt string `json:"createdAt"`
			} `json:"sys"`
			Fields map[string]any `json:"fields"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(resp.Items))
	for _, entry := range resp.Items {
		title := strFromMap(entry.Fields, mapping["title"], "title")
		slug := strFromMap(entry.Fields, mapping["slug"], "slug")
		if slug == "" {
			slug = entry.Sys.ID
		}
		body := strFromMap(entry.Fields, mapping["body"], "body")
		if body != "" && !strings.Contains(body, "<p>") {
			body = renderMarkdownHTML(body)
		}
		out = append(out, Item{
			ID:          entry.Sys.ID,
			Slug:        slug,
			Title:       title,
			Excerpt:     strFromMap(entry.Fields, mapping["excerpt"], "summary"),
			BodyHTML:    body,
			PublishedAt: entry.Sys.CreatedAt,
			Raw:         entry.Fields,
		})
	}
	return out, nil
}

func (p contentfulProvider) FetchDetail(client *http.Client, cfg, creds, mapping map[string]string, itemSlug string) (*Item, error) {
	items, err := p.FetchList(client, cfg, creds, mapping, 100)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Slug == itemSlug || items[i].ID == itemSlug {
			return &items[i], nil
		}
	}
	return nil, nil
}

func bearerIfSet(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	return "Bearer " + tok
}

func stripBasicTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			continue
		}
		if r == '>' {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(html.UnescapeString(b.String()))
}

func truncateText(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}

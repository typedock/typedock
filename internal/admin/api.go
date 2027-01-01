package admin

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/media"
)

func (h *Handler) handleAPIMediaUpload(w http.ResponseWriter, r *http.Request) {
	maxBytes := int64(16 << 20)
	if h.Config != nil && h.Config.UploadMaxBytes > 0 {
		maxBytes = h.Config.UploadMaxBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "upload exceeds maximum allowed size"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid multipart upload"})
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing file field"})
		return
	}
	defer file.Close()

	var locale string
	if value := strings.TrimSpace(r.PostFormValue("locale")); value != "" {
		locale, err = h.Site.ResolveContentLocale(value)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid media language"})
			return
		}
	}
	u := auth.CurrentUser(r.Context())
	userID := ""
	if u != nil {
		userID = u.ID
	}
	item, err := h.Media.UploadContext(r.Context(), header.Filename, file, userID, core.BasePath(r.Context()))
	if err != nil {
		status := media.UploadStatusCode(err)
		msg := core.PublicError(h.Config, "media upload failed", err)
		if media.IsClientUploadError(err) {
			msg = err.Error()
		}
		writeJSON(w, status, map[string]any{"ok": false, "error": msg})
		return
	}
	response := map[string]any{"ok": true, "media": item}
	if locale != "" {
		if err := h.Media.AddTags(r.Context(), item, []string{"lang:" + locale}, media.TagSourceLocale); err != nil {
			response["warning"] = core.PublicError(h.Config, "Media saved, but its language tag could not be saved or loaded.", err)
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) handleAPIMediaList(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	mediaType := strings.TrimSpace(r.URL.Query().Get("type"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if perPage < 1 || perPage > 100 {
		perPage = 40
	}
	locale := strings.TrimSpace(r.URL.Query().Get("locale"))
	if locale != "" && !content.ValidPublicLocale(locale) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid media language"})
		return
	}
	items, total, err := h.Media.ListForLocale(q, mediaType, locale, perPage, (page-1)*perPage, core.BasePath(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": core.PublicError(h.Config, "Failed to list media", err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"items": items,
		"total": total,
		"page":  page,
	})
}

func (h *Handler) handleAPIAutosave(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	post, err := h.Posts.GetByID(id)
	if err != nil || post == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "post not found"})
		return
	}
	u := auth.CurrentUser(r.Context())
	if !auth.CanEditContent(u, post.PostType, post.AuthorID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "forbidden"})
		return
	}
	if post.Status != "draft" {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "autosave is only allowed for draft posts"})
		return
	}

	var payload struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Excerpt string `json:"excerpt"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}

	filteredBody, _ := content.FilterUnsafeBlocksWithHosts(payload.Body, h.componentRequiredCapability(), func(cap string) bool {
		return auth.Can(u, cap)
	}, h.allowedEmbedHosts())
	if payload.Title == "" {
		payload.Title = post.Title
	}
	if err := h.Posts.AutosaveContext(content.WithPostEventSource(r.Context(), content.PostSourceAdmin), id, payload.Title, filteredBody, payload.Excerpt, u.ID); err != nil {
		if errors.Is(err, content.ErrAutosaveRequiresDraft) {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "autosave is only allowed for draft posts"})
			return
		}
		message := "Autosave failed"
		var partial *content.PartialPostSaveError
		if errors.As(err, &partial) {
			message = "Content autosaved, but revision could not be saved"
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": core.PublicError(h.Config, message, err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved_at": core.NowUTC()})
}

func (h *Handler) handleAPIOGP(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	parsed, err := core.ValidateExternalURL(rawURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	var bodyBytes []byte
	if h.HTTPFetcher != nil {
		res, fetchErr := h.HTTPFetcher.Get(r.Context(), cache.FetchOptions{
			Namespace: "ogp",
			URL:       parsed.String(),
			Accept:    "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8",
			UserAgent: "TypeDock-OGP/1.0",
			TTL:       1 * time.Hour,
			MaxBytes:  512 << 10,
		})
		if fetchErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "failed to fetch URL"})
			return
		}
		bodyBytes = res.Body
	} else {
		client := core.NewSafeHTTPClient(6 * time.Second)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, parsed.String(), nil)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		req.Header.Set("User-Agent", "TypeDock-OGP/1.0")
		resp, err := client.Do(req)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "failed to fetch URL"})
			return
		}
		defer resp.Body.Close()
		bodyBytes, _ = io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	}
	doc := string(bodyBytes)

	title := core.FirstNonEmpty(extractMeta(doc, "property", "og:title"), extractMeta(doc, "name", "twitter:title"), extractHTMLTitle(doc), parsed.Host)
	desc := core.FirstNonEmpty(extractMeta(doc, "property", "og:description"), extractMeta(doc, "name", "description"))
	image := resolveRelURL(parsed, core.FirstNonEmpty(extractMeta(doc, "property", "og:image"), extractMeta(doc, "name", "twitter:image")))
	favicon := parsed.Scheme + "://" + parsed.Host + "/favicon.ico"

	writeJSON(w, http.StatusOK, map[string]any{
		"url":         parsed.String(),
		"title":       html.UnescapeString(strings.TrimSpace(title)),
		"description": html.UnescapeString(strings.TrimSpace(desc)),
		"thumbnail":   image,
		"image":       image,
		"favicon":     favicon,
	})
}

func (h *Handler) handleAPIOEmbed(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	parsed, err := core.ValidateExternalURL(rawURL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	provider, embedHTML := content.ResolveKnownEmbed(parsed.String())
	writeJSON(w, http.StatusOK, map[string]any{"url": parsed.String(), "provider": provider, "html": embedHTML})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

var (
	titleTagRe    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	metaTagRe     = regexp.MustCompile(`(?is)<meta\s+[^>]+>`)
	attrRegexByNm = map[string]*regexp.Regexp{
		"property": regexp.MustCompile(`(?i)\bproperty\s*=\s*(?:"([^"]*)"|'([^']*)')`),
		"name":     regexp.MustCompile(`(?i)\bname\s*=\s*(?:"([^"]*)"|'([^']*)')`),
		"content":  regexp.MustCompile(`(?i)\bcontent\s*=\s*(?:"([^"]*)"|'([^']*)')`),
	}
)

func extractHTMLTitle(doc string) string {
	if m := titleTagRe.FindStringSubmatch(doc); len(m) == 2 {
		return m[1]
	}
	return ""
}

func extractMeta(doc, attrName, attrValue string) string {
	tags := metaTagRe.FindAllString(doc, 60)
	targetAttr := strings.ToLower(attrName)
	targetVal := strings.ToLower(attrValue)
	for _, tag := range tags {
		v := strings.ToLower(extractAttr(tag, targetAttr))
		if v == targetVal {
			return extractAttr(tag, "content")
		}
	}
	return ""
}

func extractAttr(tag, name string) string {
	re, ok := attrRegexByNm[strings.ToLower(name)]
	if !ok {
		re = regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(name) + `\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	}
	if m := re.FindStringSubmatch(tag); len(m) == 3 {
		if m[1] != "" {
			return m[1]
		}
		return m[2]
	}
	return ""
}

func resolveRelURL(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(ref)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return ""
	}
	return resolved.String()
}

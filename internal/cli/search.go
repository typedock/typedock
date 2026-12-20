package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/search"
)

// RunSearch executes `-cli search export [flags]`.
func RunSearch(args []string, cfg *core.Config, database *db.DB, stdout, stderr io.Writer) error {
	if len(args) == 0 || strings.TrimSpace(args[0]) != "export" {
		return &ExitError{Code: 1, Err: errors.New("usage: typedock -cli search export [--format=ndjson|json] [--type=post|page] [--updated-since=<RFC3339>] [--include-sources]")}
	}
	fs := flag.NewFlagSet("search export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	format := fs.String("format", "ndjson", "Output format: ndjson or json")
	postType := fs.String("type", "", "Filter by content type: post or page")
	updatedSinceRaw := fs.String("updated-since", "", "Only include content updated at or after this RFC3339 timestamp")
	includeSources := fs.Bool("include-sources", false, "Include cached External Source items")
	if err := fs.Parse(args[1:]); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if fs.NArg() > 0 {
		return &ExitError{Code: 1, Err: fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))}
	}
	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if outFormat != "ndjson" && outFormat != "json" {
		return &ExitError{Code: 1, Err: fmt.Errorf("unsupported format %q (use ndjson or json)", *format)}
	}
	pType := strings.ToLower(strings.TrimSpace(*postType))
	if pType != "" && pType != "post" && pType != "page" {
		return &ExitError{Code: 1, Err: fmt.Errorf("unsupported type %q (use post or page)", *postType)}
	}
	var since time.Time
	if raw := strings.TrimSpace(*updatedSinceRaw); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("invalid --updated-since (want RFC3339): %w", err)}
		}
		since = parsed
	}

	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	info := siteSvc.Info()
	basePath := ""
	if cfg != nil {
		basePath = cfg.AppBasePath
	}
	activeLocales := activeSearchLocales(siteSvc, info)

	pageMap := map[string]string{}
	pages, err := postSvc.ListAll(content.PostFilter{PostType: "page", Status: "published", OrderByID: true})
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("load pages: %w", err)}
	}
	for _, pg := range pages {
		pageMap[pg.ID] = pg.Slug
	}

	docs := make([]search.Document, 0)
	types := []string{"post", "page"}
	if pType != "" {
		types = []string{pType}
	}
	for _, typ := range types {
		items, err := postSvc.ListAll(content.PostFilter{PostType: typ, Status: "published", OrderByID: true})
		if err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("load %ss: %w", typ, err)}
		}
		for _, p := range items {
			locale := strings.ToLower(strings.TrimSpace(p.Locale))
			if locale == "" {
				locale = strings.ToLower(info.Language)
			}
			if !activeLocales[locale] {
				continue
			}
			if !meetsSearchUpdatedSince(p.UpdatedAt, since) {
				continue
			}
			docs = append(docs, search.PostDocument(p, info, basePath, pageMap[p.ParentID]))
		}
	}

	if *includeSources {
		sourceDocs, err := exportSourceDocuments(cfg, database, basePath, info, since)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		docs = append(docs, sourceDocs...)
	}

	if outFormat == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(docs); err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("write search documents: %w", err)}
		}
		return nil
	}
	enc := json.NewEncoder(stdout)
	for _, doc := range docs {
		if err := enc.Encode(doc); err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("write search document: %w", err)}
		}
	}
	return nil
}

func activeSearchLocales(siteSvc *content.SiteService, info content.SiteInfo) map[string]bool {
	out := map[string]bool{strings.ToLower(strings.TrimSpace(info.Language)): true}
	if locales, err := siteSvc.PublicLocales(); err == nil {
		for _, loc := range locales {
			if loc.Active || strings.EqualFold(loc.Code, info.Language) {
				out[strings.ToLower(strings.TrimSpace(loc.Code))] = true
			}
		}
	}
	return out
}

func meetsSearchUpdatedSince(timestamp string, since time.Time) bool {
	if since.IsZero() {
		return true
	}
	raw := strings.TrimSpace(timestamp)
	if raw == "" {
		return false
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return false
	}
	return !ts.Before(since)
}

func exportSourceDocuments(cfg *core.Config, database *db.DB, basePath string, info content.SiteInfo, since time.Time) ([]search.Document, error) {
	dataDir := ""
	appKey := ""
	if cfg != nil {
		dataDir = cfg.DataDir
		appKey = cfg.AppKey
	}
	store := cache.NewStore(filepath.Join(dataDir, "cache"))
	fetcher := cache.NewHTTPFetcher(store, core.NewSafeHTTPClient(10*time.Second), nil)
	extSvc := external.NewServiceWithFetcher(database, appKey, fetcher)
	extSvc.BasePath = basePath
	sources, err := extSvc.ListSearchable()
	if err != nil {
		return nil, fmt.Errorf("load searchable external sources: %w", err)
	}
	ctx := context.Background()
	out := make([]search.Document, 0)
	for _, src := range sources {
		if src == nil || extSvc.ProviderMode(src.Provider) != external.ModeCollection {
			continue
		}
		_, col, cold, err := extSvc.FetchCollectionCachedContext(ctx, src.Slug)
		if err != nil || cold || col == nil {
			continue
		}
		for i := range col.Items {
			it := col.Items[i]
			if !meetsSearchUpdatedSince(firstNonEmptyString(it.UpdatedAt, it.PublishedAt), since) {
				continue
			}
			urlPath := src.ItemPublicPath(it)
			if bp := core.NormalizeBasePath(basePath); bp != "" && strings.HasPrefix(urlPath, "/") {
				urlPath = bp + urlPath
			}
			publicText := strings.TrimSpace(content.StripHTMLToPlainText(it.BodyHTML))
			if publicText == "" {
				publicText = strings.TrimSpace(it.Excerpt)
			}
			tags := append([]string(nil), it.Tags...)
			if tags == nil {
				tags = []string{}
			}
			id := strings.TrimSpace(it.ID)
			if id == "" {
				id = it.EffectivePath()
			}
			id = "source:" + src.Slug + ":" + id
			out = append(out, search.Document{
				ID:          id,
				Type:        "source",
				Slug:        it.Slug,
				URL:         urlPath,
				Locale:      info.Language,
				Title:       it.Title,
				Excerpt:     it.Excerpt,
				PublicText:  publicText,
				Categories:  []string{},
				Tags:        tags,
				ParentSlug:  it.Group,
				PublishedAt: it.PublishedAt,
				UpdatedAt:   it.UpdatedAt,
			})
		}
	}
	return out, nil
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

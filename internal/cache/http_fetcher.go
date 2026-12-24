package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/typedock/typedock/internal/core"
)

const (
	defaultFetchTTL         = 10 * time.Minute
	defaultMinStaleGrace    = 24 * time.Hour
	defaultMaxResponseBytes = 4 << 20 // 4 MiB
	defaultStaleRetryWindow = 30 * time.Second
)

// FetchOptions configures a cached HTTP request (GET by default; POST supported for read-only GraphQL/query APIs).
type FetchOptions struct {
	Namespace       string
	Method          string // Defaults to http.MethodGet
	URL             string
	Accept          string
	UserAgent       string
	Headers         map[string]string
	Body            []byte
	TTL             time.Duration
	StaleGrace      time.Duration // Additional window past TTL to keep stale data for ETag & stale-if-error
	MaxBytes        int64
	BypassCache     bool         // Skip reading/writing cache (e.g. connectivity tests or OAuth token refresh)
	ForceRevalidate bool         // Skip TTL fast-path, revalidate upstream with ETag/Last-Modified, persist fresh entry, keep stale-if-error
	Client          *http.Client // Optional per-request client override
}

// FetchResult holds the response body and cache diagnostic flags.
type FetchResult struct {
	Body         []byte
	ContentType  string
	StatusCode   int
	ETag         string
	LastModified string
	FromCache    bool
	Revalidated  bool // Served from cached body after upstream returned 304 Not Modified
	Stale        bool // Served stale cached body because upstream request failed (stale-if-error)
}

// HTTPFetcher performs cached HTTP requests backed by L1+L2 Store, singleflight
// request coalescing, conditional ETag/Last-Modified validation (304), and stale-if-error fallback.
type HTTPFetcher struct {
	Store              *Store
	Client             *http.Client
	Logger             *slog.Logger
	StaleRetryCooldown time.Duration // Short cooldown after stale-if-error to avoid hammering failing upstreams
	nowFunc            func() time.Time

	sf singleflight.Group
}

// NewHTTPFetcher constructs a reusable cached HTTP fetcher.
func NewHTTPFetcher(store *Store, client *http.Client, logger *slog.Logger) *HTTPFetcher {
	if store == nil {
		store = NewStore("")
	}
	if client == nil {
		client = core.NewSafeHTTPClient(10 * time.Second)
	}
	return &HTTPFetcher{
		Store:              store,
		Client:             client,
		Logger:             logger,
		StaleRetryCooldown: defaultStaleRetryWindow,
		nowFunc:            time.Now,
	}
}

func (f *HTTPFetcher) now() time.Time {
	if f.nowFunc != nil {
		return f.nowFunc()
	}
	return time.Now()
}

func (f *HTTPFetcher) httpClient(override *http.Client) *http.Client {
	if override != nil {
		return override
	}
	if f.Client != nil {
		return f.Client
	}
	return core.NewSafeHTTPClient(10 * time.Second)
}

func (f *HTTPFetcher) resolveTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return defaultFetchTTL
	}
	return ttl
}

func (f *HTTPFetcher) resolveStaleGrace(ttl, grace time.Duration) time.Duration {
	if grace > 0 {
		return grace
	}
	computed := ttl * 10
	if computed < defaultMinStaleGrace {
		computed = defaultMinStaleGrace
	}
	return computed
}

func resolveMethod(method string) string {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		return http.MethodGet
	}
	return m
}

// buildCacheKey hashes method, URL, Accept header, sorted request headers, and body
// (without ever storing raw credentials on disk).
func buildCacheKey(opts FetchOptions) string {
	h := sha256.New()
	_, _ = h.Write([]byte(resolveMethod(opts.Method)))
	_, _ = h.Write([]byte("\n"))
	_, _ = h.Write([]byte(opts.URL))
	_, _ = h.Write([]byte("\naccept:"))
	_, _ = h.Write([]byte(opts.Accept))

	if len(opts.Headers) > 0 {
		keys := make([]string, 0, len(opts.Headers))
		for k, v := range opts.Headers {
			if strings.TrimSpace(v) == "" {
				continue
			}
			keys = append(keys, strings.ToLower(strings.TrimSpace(k)))
		}
		sort.Strings(keys)
		// Map normalized key -> original value for deterministic hashing
		normVals := make(map[string]string, len(keys))
		for k, v := range opts.Headers {
			if strings.TrimSpace(v) == "" {
				continue
			}
			normVals[strings.ToLower(strings.TrimSpace(k))] = v
		}
		for _, k := range keys {
			_, _ = h.Write([]byte("\n"))
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte(":"))
			_, _ = h.Write([]byte(normVals[k]))
		}
	}
	if len(opts.Body) > 0 {
		_, _ = h.Write([]byte("\nbody:"))
		_, _ = h.Write(opts.Body)
	}
	return "http:" + hex.EncodeToString(h.Sum(nil))
}

// Do executes a cached HTTP request according to opts (alias of Get for clarity with POST/GraphQL requests).
func (f *HTTPFetcher) Do(ctx context.Context, opts FetchOptions) (*FetchResult, error) {
	return f.Get(ctx, opts)
}

// Invalidate removes the cached HTTP response for opts from L1 and L2.
func (f *HTTPFetcher) Invalidate(opts FetchOptions) error {
	if f == nil || f.Store == nil {
		return nil
	}
	return f.Store.Delete(sanitizeNamespace(opts.Namespace), buildCacheKey(opts))
}

// Get retrieves the target URL with L1+L2 caching, singleflight coalescing, ETag/Last-Modified
// conditional requests (304 Not Modified), and stale-if-error fallback.
func (f *HTTPFetcher) Get(ctx context.Context, opts FetchOptions) (*FetchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}

	if opts.BypassCache || f.Store == nil {
		return f.doUpstream(ctx, opts, nil, maxBytes)
	}

	ns := sanitizeNamespace(opts.Namespace)
	cacheKey := buildCacheKey(opts)
	ttl := f.resolveTTL(opts.TTL)
	grace := f.resolveStaleGrace(ttl, opts.StaleGrace)

	// Fast path: L1/L2 fresh hit (skipped when ForceRevalidate is set)
	if !opts.ForceRevalidate {
		if ent, state := f.Store.Get(ns, cacheKey); state == LookupFresh {
			return entryToResult(ent, true, false, false), nil
		}
	}

	// Coalesce concurrent upstream fetches for the exact same (namespace, key)
	sfKey := ns + ":" + cacheKey
	if opts.ForceRevalidate {
		sfKey += ":reval"
	}
	val, err, _ := f.sf.Do(sfKey, func() (any, error) {
		ent, state := f.Store.Get(ns, cacheKey)
		if !opts.ForceRevalidate && state == LookupFresh {
			return entryToResult(ent, true, false, false), nil
		}

		var staleEnt *Entry
		if state == LookupStale || (opts.ForceRevalidate && state == LookupFresh) {
			staleEnt = ent
		}

		res, fetchErr := f.doUpstream(ctx, opts, staleEnt, maxBytes)
		now := f.now()

		if fetchErr != nil {
			// Stale-If-Error fallback
			if staleEnt != nil {
				if f.Logger != nil {
					f.Logger.Warn("serving stale cached HTTP response after upstream error",
						"namespace", ns, "url", opts.URL, "err", fetchErr)
				}
				// Apply a short retry cooldown so a burst of requests doesn't hammer a failing upstream
				if f.StaleRetryCooldown > 0 {
					cooldown := f.StaleRetryCooldown
					if cooldown > ttl {
						cooldown = ttl
					}
					nextExp := now.Add(cooldown)
					if nextExp.After(staleEnt.StaleUntil) {
						nextExp = staleEnt.StaleUntil
					}
					cooled := staleEnt.Clone()
					cooled.ExpiresAt = nextExp
					_ = f.Store.Set(ns, cacheKey, cooled)
				}
				return entryToResult(staleEnt, true, false, true), nil
			}
			return nil, fetchErr
		}

		// Persist fresh (or 304-revalidated) entry to L1 + L2
		newEnt := &Entry{
			Key:          cacheKey,
			Body:         res.Body,
			ContentType:  res.ContentType,
			ETag:         res.ETag,
			LastModified: res.LastModified,
			StatusCode:   res.StatusCode,
			FetchedAt:    now,
			ExpiresAt:    now.Add(ttl),
			StaleUntil:   now.Add(ttl + grace),
		}
		_ = f.Store.Set(ns, cacheKey, newEnt)
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	res := val.(*FetchResult)
	// Return an independent copy so concurrent singleflight waiters never race on Body slices
	return cloneResult(res), nil
}

func (f *HTTPFetcher) doUpstream(ctx context.Context, opts FetchOptions, staleEnt *Entry, maxBytes int64) (*FetchResult, error) {
	method := resolveMethod(opts.Method)
	var bodyReader io.Reader
	if len(opts.Body) > 0 {
		bodyReader = bytes.NewReader(opts.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, opts.URL, bodyReader)
	if err != nil {
		return nil, err
	}
	if opts.Accept != "" {
		req.Header.Set("Accept", opts.Accept)
	}
	if opts.UserAgent != "" {
		req.Header.Set("User-Agent", opts.UserAgent)
	}
	for k, v := range opts.Headers {
		if strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	if staleEnt != nil && method == http.MethodGet {
		if staleEnt.ETag != "" && req.Header.Get("If-None-Match") == "" {
			req.Header.Set("If-None-Match", staleEnt.ETag)
		}
		if staleEnt.LastModified != "" && req.Header.Get("If-Modified-Since") == "" {
			req.Header.Set("If-Modified-Since", staleEnt.LastModified)
		}
	}

	resp, err := f.httpClient(opts.Client).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Conditional validation hit: 304 Not Modified
	if resp.StatusCode == http.StatusNotModified && staleEnt != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		etag := resp.Header.Get("ETag")
		if etag == "" {
			etag = staleEnt.ETag
		}
		lastMod := resp.Header.Get("Last-Modified")
		if lastMod == "" {
			lastMod = staleEnt.LastModified
		}
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = staleEnt.ContentType
		}
		status := staleEnt.StatusCode
		if status == 0 {
			status = http.StatusOK
		}
		return &FetchResult{
			Body:         append([]byte(nil), staleEnt.Body...),
			ContentType:  ct,
			StatusCode:   status,
			ETag:         etag,
			LastModified: lastMod,
			FromCache:    true,
			Revalidated:  true,
		}, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		preview := strings.TrimSpace(string(body[:min(len(body), 200)]))
		return nil, fmt.Errorf("upstream status %d: %s", resp.StatusCode, preview)
	}

	return &FetchResult{
		Body:         body,
		ContentType:  resp.Header.Get("Content-Type"),
		StatusCode:   resp.StatusCode,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}, nil
}

func entryToResult(ent *Entry, fromCache, revalidated, stale bool) *FetchResult {
	return &FetchResult{
		Body:         append([]byte(nil), ent.Body...),
		ContentType:  ent.ContentType,
		StatusCode:   ent.StatusCode,
		ETag:         ent.ETag,
		LastModified: ent.LastModified,
		FromCache:    fromCache,
		Revalidated:  revalidated,
		Stale:        stale,
	}
}

func cloneResult(r *FetchResult) *FetchResult {
	if r == nil {
		return nil
	}
	cp := *r
	if r.Body != nil {
		cp.Body = make([]byte, len(r.Body))
		copy(cp.Body, r.Body)
	}
	return &cp
}

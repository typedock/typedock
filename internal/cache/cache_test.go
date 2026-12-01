package cache

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStoreL1L2PersistenceAndCrossWorkerInvalidation(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	workerA := NewStore(dir)
	workerA.nowFunc = func() time.Time { return now }

	ent := &Entry{
		Body:       []byte(`{"hello":"world"}`),
		ETag:       `"v1"`,
		FetchedAt:  now,
		ExpiresAt:  now.Add(5 * time.Minute),
		StaleUntil: now.Add(24 * time.Hour),
	}
	if err := workerA.Set("external-docs", "k1", ent); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Worker B (separate process / FastCGI worker) reads from L2 disk and promotes to its own L1
	workerB := NewStore(dir)
	workerB.nowFunc = func() time.Time { return now }

	got, state := workerB.Get("external-docs", "k1")
	if state != LookupFresh || got == nil || string(got.Body) != `{"hello":"world"}` || got.ETag != `"v1"` {
		t.Fatalf("workerB L2 read failed: state=%v ent=%#v", state, got)
	}

	// Worker A clears the namespace -> bumps .generation on disk -> Worker B's L1 must invalidate
	if err := workerA.Clear("external-docs"); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if got2, state2 := workerB.Get("external-docs", "k1"); state2 != LookupMiss || got2 != nil {
		t.Fatalf("expected workerB L1 to be invalidated after workerA Clear, got state=%v ent=%#v", state2, got2)
	}
}

func TestHTTPFetcherSingleflightCoalescing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(60 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	fetcher := NewHTTPFetcher(store, srv.Client(), nil)

	const concurrency = 25
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := fetcher.Get(context.Background(), FetchOptions{
				Namespace: "external-burst",
				URL:       srv.URL + "/items",
				TTL:       time.Minute,
			})
			if err != nil {
				errs <- err
				return
			}
			if string(res.Body) != `{"ok":true}` {
				errs <- os.ErrInvalid
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent fetch error: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce %d concurrent requests into 1 upstream call, got %d", concurrency, got)
	}
}

func TestHTTPFetcherETag304AndStaleIfError(t *testing.T) {
	var (
		hits           atomic.Int32
		failUpstream   atomic.Bool
		sawIfNoneMatch atomic.Value
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if failUpstream.Load() {
			w.WriteHeader(http.StatusForbidden) // e.g., GitHub API rate limit
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			return
		}
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			sawIfNoneMatch.Store(inm)
			if inm == `"etag-v1"` {
				w.Header().Set("ETag", `"etag-v1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Set("ETag", `"etag-v1"`)
		w.Header().Set("Last-Modified", "Tue, 01 Dec 2026 00:00:00 GMT")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"doc":"cached-content"}`))
	}))
	defer srv.Close()

	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()
	store := NewStore(cacheDir)
	store.nowFunc = func() time.Time { return clock }
	fetcher := NewHTTPFetcher(store, srv.Client(), nil)
	fetcher.nowFunc = func() time.Time { return clock }
	fetcher.StaleRetryCooldown = 30 * time.Second

	opts := FetchOptions{
		Namespace:  "external-gh",
		URL:        srv.URL + "/docs",
		TTL:        5 * time.Minute,
		StaleGrace: 24 * time.Hour,
	}

	// 1. Cold fetch -> 200 OK
	res1, err := fetcher.Get(context.Background(), opts)
	if err != nil || res1.FromCache || res1.ETag != `"etag-v1"` || string(res1.Body) != `{"doc":"cached-content"}` {
		t.Fatalf("cold fetch unexpected: res=%#v err=%v", res1, err)
	}

	// 2. Restart simulation (new Store + new HTTPFetcher reading L2 disk) -> fresh L2 hit, 0 upstream calls
	store2 := NewStore(cacheDir)
	store2.nowFunc = func() time.Time { return clock }
	fetcher2 := NewHTTPFetcher(store2, srv.Client(), nil)
	fetcher2.nowFunc = func() time.Time { return clock }
	fetcher2.StaleRetryCooldown = 30 * time.Second

	res2, err := fetcher2.Get(context.Background(), opts)
	if err != nil || !res2.FromCache || res2.Revalidated || hits.Load() != 1 {
		t.Fatalf("expected L2 disk hit after restart: res=%#v hits=%d err=%v", res2, hits.Load(), err)
	}

	// 3. Advance past TTL -> conditional GET with If-None-Match -> 304 Not Modified
	clock = clock.Add(6 * time.Minute)
	res3, err := fetcher2.Get(context.Background(), opts)
	if err != nil || !res3.Revalidated || string(res3.Body) != `{"doc":"cached-content"}` {
		t.Fatalf("expected 304 revalidation: res=%#v err=%v", res3, err)
	}
	if inm, _ := sawIfNoneMatch.Load().(string); inm != `"etag-v1"` {
		t.Fatalf("expected If-None-Match header %q, got %q", `"etag-v1"`, inm)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 upstream hits after 304, got %d", hits.Load())
	}

	// Immediately after 304, TTL is extended so next call must hit cache without hitting upstream
	res3b, err := fetcher2.Get(context.Background(), opts)
	if err != nil || !res3b.FromCache || hits.Load() != 2 {
		t.Fatalf("expected fresh hit after 304 extension: res=%#v hits=%d err=%v", res3b, hits.Load(), err)
	}

	// 4. Advance past TTL again while upstream fails (403 rate limit) -> Stale-If-Error fallback
	clock = clock.Add(6 * time.Minute)
	failUpstream.Store(true)
	res4, err := fetcher2.Get(context.Background(), opts)
	if err != nil || !res4.Stale || string(res4.Body) != `{"doc":"cached-content"}` {
		t.Fatalf("expected stale-if-error fallback: res=%#v err=%v", res4, err)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3 upstream hits, got %d", hits.Load())
	}

	// 5. Within StaleRetryCooldown (30s), subsequent calls should not hammer failing upstream
	clock = clock.Add(10 * time.Second)
	res5, err := fetcher2.Get(context.Background(), opts)
	if err != nil || !res5.FromCache || hits.Load() != 3 {
		t.Fatalf("expected cooldown hit without extra upstream call: res=%#v hits=%d err=%v", res5, hits.Load(), err)
	}
}

func TestHTTPFetcherCredentialIsolationAndNoSecretLeakOnDisk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"auth":"` + r.Header.Get("Authorization") + `"}`))
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	fetcher := NewHTTPFetcher(NewStore(cacheDir), srv.Client(), nil)

	resA, err := fetcher.Get(context.Background(), FetchOptions{
		Namespace: "external-sec",
		URL:       srv.URL + "/private",
		Headers:   map[string]string{"Authorization": "Bearer super-secret-token-A"},
		TTL:       time.Minute,
	})
	if err != nil || !strings.Contains(string(resA.Body), "super-secret-token-A") {
		t.Fatalf("resA unexpected: %v %s", err, string(resA.Body))
	}

	resB, err := fetcher.Get(context.Background(), FetchOptions{
		Namespace: "external-sec",
		URL:       srv.URL + "/private",
		Headers:   map[string]string{"Authorization": "Bearer super-secret-token-B"},
		TTL:       time.Minute,
	})
	if err != nil || !strings.Contains(string(resB.Body), "super-secret-token-B") {
		t.Fatalf("expected distinct cache entry for different credential: %v %s", err, string(resB.Body))
	}

	// Ensure cache key & metadata files on disk never contain raw credential values in filenames or key field
	entries, err := os.ReadDir(filepath.Join(cacheDir, "external-sec"))
	if err != nil || len(entries) < 2 {
		t.Fatalf("expected 2 cache files on disk, err=%v count=%d", err, len(entries))
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "super-secret") {
			t.Fatalf("cache filename leaked secret: %s", e.Name())
		}
	}
}

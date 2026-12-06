package cache

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// LookupState indicates whether a cached entry is absent, fresh, or stale (usable for ETag/stale-if-error).
type LookupState int

const (
	LookupMiss LookupState = iota
	LookupFresh
	LookupStale
)

// Entry represents a cached payload with TTL, stale grace window, and HTTP validators.
type Entry struct {
	Key          string    `json:"key"`
	Body         []byte    `json:"body"`
	ContentType  string    `json:"content_type,omitempty"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	StatusCode   int       `json:"status_code,omitempty"`
	FetchedAt    time.Time `json:"fetched_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	StaleUntil   time.Time `json:"stale_until"`
}

// Clone returns a deep copy of Entry so callers cannot mutate shared L1 memory.
func (e *Entry) Clone() *Entry {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Body != nil {
		cp.Body = make([]byte, len(e.Body))
		copy(cp.Body, e.Body)
	}
	return &cp
}

type l1Namespace struct {
	generation string
	entries    map[string]*Entry
}

// Store provides a thread-safe, two-tier (L1 in-memory + L2 atomic filesystem) cache
// with multi-process invalidation suitable for both Standalone/Docker and FastCGI workers.
const defaultMaxL1Entries = 512

type Store struct {
	baseDir      string
	nowFunc      func() time.Time
	maxL1Entries int

	mu sync.RWMutex
	l1 map[string]*l1Namespace
}

// NewStore creates a Store backed by baseDir on disk (L2) and an in-memory map (L1).
// If baseDir is empty, Store operates as L1-only (useful for ephemeral/in-memory tests).
func NewStore(baseDir string) *Store {
	return &Store{
		baseDir:      strings.TrimSpace(baseDir),
		nowFunc:      time.Now,
		maxL1Entries: defaultMaxL1Entries,
		l1:           make(map[string]*l1Namespace),
	}
}

// SetMaxL1Entries configures the maximum number of entries retained in L1 memory per namespace.
func (s *Store) SetMaxL1Entries(n int) {
	s.mu.Lock()
	s.maxL1Entries = n
	s.mu.Unlock()
}

func (s *Store) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

var unsafeNamespaceRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func sanitizeNamespace(ns string) string {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return "default"
	}
	ns = unsafeNamespaceRe.ReplaceAllString(ns, "_")
	ns = strings.Trim(ns, "._-")
	if ns == "" {
		return "default"
	}
	return ns
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (s *Store) nsDir(ns string) string {
	return filepath.Join(s.baseDir, sanitizeNamespace(ns))
}

func (s *Store) entryPath(ns, key string) string {
	return filepath.Join(s.nsDir(ns), hashKey(key)+".json")
}

func (s *Store) generationPath(ns string) string {
	return filepath.Join(s.nsDir(ns), ".generation")
}

// Generation returns the current invalidation generation token for a namespace.
// Across multiple FastCGI workers, bumping .generation on disk invalidates all workers' L1 caches.
func (s *Store) Generation(ns string) string {
	safeNS := sanitizeNamespace(ns)
	if s.baseDir == "" {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if bucket, ok := s.l1[safeNS]; ok {
			return bucket.generation
		}
		return ""
	}
	raw, err := os.ReadFile(s.generationPath(safeNS))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (s *Store) classify(ent *Entry, now time.Time) LookupState {
	if ent == nil {
		return LookupMiss
	}
	if !ent.ExpiresAt.IsZero() && now.Before(ent.ExpiresAt) {
		return LookupFresh
	}
	if !ent.StaleUntil.IsZero() && now.Before(ent.StaleUntil) {
		return LookupStale
	}
	return LookupMiss
}

// Get looks up an entry in L1 then L2, returning its cloned copy and freshness state.
func (s *Store) Get(namespace, key string) (*Entry, LookupState) {
	safeNS := sanitizeNamespace(namespace)
	now := s.now()
	diskGen := s.Generation(safeNS)

	// 1. Check L1
	s.mu.RLock()
	bucket, ok := s.l1[safeNS]
	if ok && bucket.generation == diskGen {
		if ent, exists := bucket.entries[key]; exists {
			state := s.classify(ent, now)
			cloned := ent.Clone()
			s.mu.RUnlock()
			if state != LookupMiss {
				return cloned, state
			}
			// Past StaleUntil: purge from L1 & L2
			_ = s.Delete(safeNS, key)
			return nil, LookupMiss
		}
	}
	s.mu.RUnlock()

	// If another worker bumped .generation, discard stale L1 bucket
	if ok && bucket.generation != diskGen {
		s.mu.Lock()
		if cur, exists := s.l1[safeNS]; exists && cur.generation != diskGen {
			s.l1[safeNS] = &l1Namespace{
				generation: diskGen,
				entries:    make(map[string]*Entry),
			}
		}
		s.mu.Unlock()
	}

	// 2. Check L2 on disk
	if s.baseDir == "" {
		return nil, LookupMiss
	}
	raw, err := os.ReadFile(s.entryPath(safeNS, key))
	if err != nil {
		return nil, LookupMiss
	}
	var ent Entry
	if err := json.Unmarshal(raw, &ent); err != nil {
		_ = os.Remove(s.entryPath(safeNS, key))
		return nil, LookupMiss
	}
	state := s.classify(&ent, now)
	if state == LookupMiss {
		_ = os.Remove(s.entryPath(safeNS, key))
		return nil, LookupMiss
	}

	// Promote to L1
	s.putL1(safeNS, diskGen, key, &ent)
	return ent.Clone(), state
}

func (s *Store) putL1(safeNS, gen, key string, ent *Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, ok := s.l1[safeNS]
	if !ok || bucket.generation != gen {
		bucket = &l1Namespace{
			generation: gen,
			entries:    make(map[string]*Entry),
		}
		s.l1[safeNS] = bucket
	}
	maxEntries := s.maxL1Entries
	if maxEntries <= 0 {
		maxEntries = defaultMaxL1Entries
	}
	if _, exists := bucket.entries[key]; !exists && len(bucket.entries) >= maxEntries {
		now := s.now()
		// First prune entries past StaleUntil.
		for k, existing := range bucket.entries {
			if s.classify(existing, now) == LookupMiss {
				delete(bucket.entries, k)
			}
		}
		// If still at capacity, evict the oldest entry by FetchedAt/ExpiresAt.
		for len(bucket.entries) >= maxEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, existing := range bucket.entries {
				ts := existing.FetchedAt
				if ts.IsZero() {
					ts = existing.ExpiresAt
				}
				if first || ts.Before(oldestTime) {
					first = false
					oldestKey = k
					oldestTime = ts
				}
			}
			if first {
				break
			}
			delete(bucket.entries, oldestKey)
		}
	}
	bucket.entries[key] = ent.Clone()
}

// Set stores an entry in L1 and atomically persists it to L2 (when baseDir is configured).
func (s *Store) Set(namespace, key string, ent *Entry) error {
	if ent == nil {
		return nil
	}
	safeNS := sanitizeNamespace(namespace)
	cloned := ent.Clone()
	cloned.Key = key

	diskGen := s.Generation(safeNS)
	s.putL1(safeNS, diskGen, key, cloned)

	if s.baseDir == "" {
		return nil
	}
	dir := s.nsDir(safeNS)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create cache dir: %w", err)
	}
	raw, err := json.Marshal(cloned)
	if err != nil {
		return fmt.Errorf("marshal cache entry: %w", err)
	}
	return atomicWriteFile(s.entryPath(safeNS, key), raw, 0o600)
}

// Delete removes a single cached key from L1 and L2.
func (s *Store) Delete(namespace, key string) error {
	safeNS := sanitizeNamespace(namespace)
	s.mu.Lock()
	if bucket, ok := s.l1[safeNS]; ok {
		delete(bucket.entries, key)
	}
	s.mu.Unlock()

	if s.baseDir == "" {
		return nil
	}
	err := os.Remove(s.entryPath(safeNS, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// MarkStale expires all currently cached entries in a namespace (setting ExpiresAt in the past)
// while keeping their bodies, ETags, Last-Modified headers, and StaleUntil windows intact for
// conditional revalidation (304) and stale-if-error fallback. It also bumps the namespace
// generation token so other workers sharing the filesystem invalidate their L1 caches automatically.
func (s *Store) MarkStale(namespace string) error {
	safeNS := sanitizeNamespace(namespace)
	newGen := newGenerationToken()
	past := s.now().Add(-time.Second)

	if s.baseDir == "" {
		s.mu.Lock()
		if bucket, ok := s.l1[safeNS]; ok {
			bucket.generation = newGen
			for k, ent := range bucket.entries {
				if ent == nil {
					continue
				}
				if ent.ExpiresAt.IsZero() || ent.ExpiresAt.After(past) {
					cp := ent.Clone()
					cp.ExpiresAt = past
					bucket.entries[k] = cp
				}
			}
		} else {
			s.l1[safeNS] = &l1Namespace{
				generation: newGen,
				entries:    make(map[string]*Entry),
			}
		}
		s.mu.Unlock()
		return nil
	}

	s.mu.Lock()
	s.l1[safeNS] = &l1Namespace{
		generation: newGen,
		entries:    make(map[string]*Entry),
	}
	s.mu.Unlock()

	dir := s.nsDir(safeNS)
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			fullPath := filepath.Join(dir, e.Name())
			raw, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				continue
			}
			var ent Entry
			if unmarshalErr := json.Unmarshal(raw, &ent); unmarshalErr != nil {
				continue
			}
			if ent.ExpiresAt.IsZero() || ent.ExpiresAt.After(past) {
				ent.ExpiresAt = past
				if updated, marshalErr := json.Marshal(&ent); marshalErr == nil {
					_ = atomicWriteFile(fullPath, updated, 0o600)
				}
			}
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return atomicWriteFile(s.generationPath(safeNS), []byte(newGen+"\n"), 0o600)
}

// Clear removes all cached entries in a namespace (L1 + L2) and bumps the generation token
// so other workers sharing the same filesystem invalidate their L1 caches automatically.
func (s *Store) Clear(namespace string) error {
	safeNS := sanitizeNamespace(namespace)
	newGen := newGenerationToken()

	s.mu.Lock()
	s.l1[safeNS] = &l1Namespace{
		generation: newGen,
		entries:    make(map[string]*Entry),
	}
	s.mu.Unlock()

	if s.baseDir == "" {
		return nil
	}
	dir := s.nsDir(safeNS)
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return atomicWriteFile(s.generationPath(safeNS), []byte(newGen+"\n"), 0o600)
}

// ClearPrefix clears all namespaces whose sanitized name starts with prefix.
func (s *Store) ClearPrefix(prefix string) error {
	safePrefix := sanitizeNamespace(prefix)
	targets := map[string]struct{}{}

	s.mu.RLock()
	for ns := range s.l1 {
		if strings.HasPrefix(ns, safePrefix) {
			targets[ns] = struct{}{}
		}
	}
	s.mu.RUnlock()

	if s.baseDir != "" {
		if entries, err := os.ReadDir(s.baseDir); err == nil {
			for _, e := range entries {
				if e.IsDir() && strings.HasPrefix(e.Name(), safePrefix) {
					targets[e.Name()] = struct{}{}
				}
			}
		}
	}

	var firstErr error
	for ns := range targets {
		if err := s.Clear(ns); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func newGenerationToken() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%d-%s", time.Now().UnixNano(), hex.EncodeToString(b))
}

func atomicWriteFile(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

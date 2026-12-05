package cache

import (
	"fmt"
	"testing"
	"time"
)

func TestStoreL1MaxEntriesEviction(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	st := NewStore(dir)
	st.nowFunc = func() time.Time { return now }
	st.SetMaxL1Entries(3)

	for i := 0; i < 6; i++ {
		ts := now.Add(time.Duration(i) * time.Second)
		if err := st.Set("ext", fmt.Sprintf("k%d", i), &Entry{
			Body:       []byte(fmt.Sprintf("val-%d", i)),
			FetchedAt:  ts,
			ExpiresAt:  now.Add(10 * time.Minute),
			StaleUntil: now.Add(20 * time.Minute),
		}); err != nil {
			t.Fatalf("Set k%d: %v", i, err)
		}
	}

	st.mu.RLock()
	l1Count := len(st.l1["ext"].entries)
	st.mu.RUnlock()
	if l1Count > 3 {
		t.Fatalf("L1 entry count = %d, want <= 3", l1Count)
	}

	// Evicted oldest entry k0 must still be recoverable from L2 disk cache.
	ent, state := st.Get("ext", "k0")
	if state != LookupFresh || ent == nil || string(ent.Body) != "val-0" {
		t.Fatalf("expected k0 from L2, got state=%v ent=%+v", state, ent)
	}
}

func TestStoreL1EvictionWithEmptyStringKey(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	st := NewStore(dir)
	st.nowFunc = func() time.Time { return now }
	st.SetMaxL1Entries(3)

	// Insert empty-string key as the oldest entry; previously this stalled the eviction loop.
	if err := st.Set("ext", "", &Entry{
		Body:       []byte("empty-key-val"),
		FetchedAt:  now,
		ExpiresAt:  now.Add(10 * time.Minute),
		StaleUntil: now.Add(20 * time.Minute),
	}); err != nil {
		t.Fatalf("Set empty key: %v", err)
	}

	for i := 1; i <= 6; i++ {
		ts := now.Add(time.Duration(i) * time.Second)
		if err := st.Set("ext", fmt.Sprintf("k%d", i), &Entry{
			Body:       []byte(fmt.Sprintf("val-%d", i)),
			FetchedAt:  ts,
			ExpiresAt:  now.Add(10 * time.Minute),
			StaleUntil: now.Add(20 * time.Minute),
		}); err != nil {
			t.Fatalf("Set k%d: %v", i, err)
		}
	}

	st.mu.RLock()
	l1Count := len(st.l1["ext"].entries)
	_, hasEmptyInL1 := st.l1["ext"].entries[""]
	st.mu.RUnlock()
	if l1Count > 3 {
		t.Fatalf("L1 entry count with empty key = %d, want <= 3", l1Count)
	}
	if hasEmptyInL1 {
		t.Fatalf("expected oldest empty-string key to be evicted from L1")
	}

	// Empty key must still be recoverable from L2 disk cache.
	ent, state := st.Get("ext", "")
	if state != LookupFresh || ent == nil || string(ent.Body) != "empty-key-val" {
		t.Fatalf("expected empty key from L2, got state=%v ent=%+v", state, ent)
	}
}

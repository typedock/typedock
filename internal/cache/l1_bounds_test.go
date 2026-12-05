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

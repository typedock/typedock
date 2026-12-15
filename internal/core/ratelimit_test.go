package core

import (
	"testing"
	"time"
)

func TestStrictRateLimiterFailCloseAndBounds(t *testing.T) {
	rl := NewStrictRateLimiter(2, time.Minute, 2)

	// Fill capacity with 2 distinct keys and exhaust key-1.
	if !rl.Allow("ip-1") {
		t.Fatal("ip-1 1st should pass")
	}
	if !rl.Allow("ip-1") {
		t.Fatal("ip-1 2nd should pass")
	}
	if rl.Allow("ip-1") {
		t.Fatal("ip-1 3rd should be rejected")
	}
	if !rl.Allow("ip-2") {
		t.Fatal("ip-2 1st should pass")
	}

	// Unseen key while map is full must fail closed without evicting or resetting ip-1.
	if rl.Allow("ip-3") {
		t.Fatal("unseen ip-3 should fail closed when capacity is full")
	}
	if len(rl.entries) != 2 {
		t.Fatalf("expected bounded map size 2, got %d", len(rl.entries))
	}
	if rl.Allow("ip-1") {
		t.Fatal("ip-1 must remain blocked after flood attempt")
	}

	// Existing key with remaining quota should still work.
	if !rl.Allow("ip-2") {
		t.Fatal("ip-2 2nd should still pass")
	}
	if rl.Allow("ip-2") {
		t.Fatal("ip-2 3rd should be rejected")
	}
}

package core

import (
	"sync"
	"time"
)

// RateLimiter provides a lightweight, bounded-memory fixed/sliding window per-key rate limiter.
type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	entries   map[string]*rateEntry
	maxKeys   int
	failClose bool
	lastGC    time.Time
}

type rateEntry struct {
	count   int
	resetAt time.Time
}

// NewRateLimiter creates a per-key rate limiter allowing up to limit requests per window.
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 30
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		limit:   limit,
		window:  window,
		entries: make(map[string]*rateEntry),
		maxKeys: 10000,
		lastGC:  time.Now(),
	}
}

// NewStrictRateLimiter creates a bounded-memory rate limiter that fails closed (returns false)
// for unseen keys when the map remains full after pruning expired entries. This prevents both
// memory exhaustion under distributed floods and counter resets for active attackers.
func NewStrictRateLimiter(limit int, window time.Duration, maxKeys int) *RateLimiter {
	rl := NewRateLimiter(limit, window)
	if maxKeys > 0 {
		rl.maxKeys = maxKeys
	}
	rl.failClose = true
	return rl
}

// Allow reports whether key is allowed to proceed right now and consumes one token.
func (rl *RateLimiter) Allow(key string) bool {
	if rl == nil {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	// Fast path for existing active entries in fail-close mode so a flood of new keys
	// cannot reset counters for already-tracked keys.
	if e, ok := rl.entries[key]; ok {
		if now.After(e.resetAt) {
			e.count = 1
			e.resetAt = now.Add(rl.window)
			return true
		}
		if e.count >= rl.limit {
			return false
		}
		e.count++
		return true
	}

	if now.Sub(rl.lastGC) >= rl.window || len(rl.entries) >= rl.maxKeys {
		for k, e := range rl.entries {
			if now.After(e.resetAt) {
				delete(rl.entries, k)
			}
		}
		if len(rl.entries) >= rl.maxKeys {
			if rl.failClose {
				rl.lastGC = now
				return false
			}
			// Hard cap to prevent memory exhaustion under distributed flood
			clear(rl.entries)
		}
		rl.lastGC = now
	}

	rl.entries[key] = &rateEntry{
		count:   1,
		resetAt: now.Add(rl.window),
	}
	return true
}

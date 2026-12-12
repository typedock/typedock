package core

import (
	"sync"
	"time"
)

// RateLimiter provides a lightweight, bounded-memory fixed/sliding window per-key rate limiter.
type RateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	entries map[string]*rateEntry
	maxKeys int
	lastGC  time.Time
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

// Allow reports whether key is allowed to proceed right now and consumes one token.
func (rl *RateLimiter) Allow(key string) bool {
	if rl == nil {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.lastGC) >= rl.window || len(rl.entries) >= rl.maxKeys {
		for k, e := range rl.entries {
			if now.After(e.resetAt) {
				delete(rl.entries, k)
			}
		}
		if len(rl.entries) >= rl.maxKeys {
			// Hard cap to prevent memory exhaustion under distributed flood
			clear(rl.entries)
		}
		rl.lastGC = now
	}

	e, ok := rl.entries[key]
	if !ok || now.After(e.resetAt) {
		rl.entries[key] = &rateEntry{
			count:   1,
			resetAt: now.Add(rl.window),
		}
		return true
	}
	if e.count >= rl.limit {
		return false
	}
	e.count++
	return true
}

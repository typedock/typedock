package plugin

import (
	"sync"
	"time"
)

type cacheEntry struct {
	val       any
	expiresAt time.Time
}

// Cache is a simple thread-safe in-memory TTL cache shared across plugins with namespace isolation.
type Cache struct {
	mu     sync.RWMutex
	items  map[string]cacheEntry
	maxTTL time.Duration // when > 0, caps all entries and disallows non-expiring entries (stateless mode)
}

func NewCache() *Cache {
	return &Cache{items: make(map[string]cacheEntry)}
}

// SetMaxTTL enforces an upper bound on cache entry lifetimes (used in stateless multi-instance mode).
func (c *Cache) SetMaxTTL(d time.Duration) {
	c.mu.Lock()
	c.maxTTL = d
	c.mu.Unlock()
}

func (c *Cache) Get(namespace, key string) (any, bool) {
	c.mu.RLock()
	e, ok := c.items[namespace+":"+key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if !e.expiresAt.IsZero() && time.Now().After(e.expiresAt) {
		c.Delete(namespace, key)
		return nil, false
	}
	return e.val, true
}

func (c *Cache) Set(namespace, key string, val any, ttlSeconds int) {
	c.mu.Lock()
	maxTTL := c.maxTTL
	var exp time.Time
	if ttlSeconds > 0 {
		dur := time.Duration(ttlSeconds) * time.Second
		if maxTTL > 0 && dur > maxTTL {
			dur = maxTTL
		}
		exp = time.Now().Add(dur)
	} else if maxTTL > 0 {
		exp = time.Now().Add(maxTTL)
	}
	c.items[namespace+":"+key] = cacheEntry{val: val, expiresAt: exp}
	c.mu.Unlock()
}

func (c *Cache) Delete(namespace, key string) {
	c.mu.Lock()
	delete(c.items, namespace+":"+key)
	c.mu.Unlock()
}

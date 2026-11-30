package datastore

import (
	"sync"
	"time"
)

type cacheEntry struct {
	value     any
	expiresAt time.Time
}

// ttlCache is a lightweight concurrency-safe in-memory TTL cache.
// Callers must NEVER hold the cache lock across network/gRPC I/O;
// get/set/invalidate acquire the lock strictly for map operations.
type ttlCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	entries map[string]cacheEntry
	nowFunc func() time.Time
}

func newTTLCache(ttl time.Duration) *ttlCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &ttlCache{
		ttl:     ttl,
		entries: make(map[string]cacheEntry),
		nowFunc: time.Now,
	}
}

func (c *ttlCache) get(key string) (any, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false
	}
	now := c.nowFunc()
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return entry.value, true
}

func (c *ttlCache) set(key string, val any) {
	if c == nil || c.ttl <= 0 {
		return
	}
	exp := c.nowFunc().Add(c.ttl)
	c.mu.Lock()
	c.entries[key] = cacheEntry{
		value:     val,
		expiresAt: exp,
	}
	c.mu.Unlock()
}

func (c *ttlCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

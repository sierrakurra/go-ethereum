// Copyright 2024 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

// Package ttlcache implements a generic, concurrency-safe cache with per-entry
// time-to-live (TTL) expiration and least-recently-used (LRU) eviction once a
// configured capacity is exceeded.
//
// The cache is intentionally decoupled from any concrete data type so it can be
// reused to store different Ethereum state entities (accounts, contract code and
// individual storage slots). Expiration is evaluated lazily on access; an
// optional background janitor can be started to reclaim memory proactively.
package ttlcache

import (
	"container/list"
	"sync"
	"time"
)

// Stats summarizes the runtime counters of a cache instance.
type Stats struct {
	Items       int
	Capacity    int
	Hits        uint64
	Misses      uint64
	Evictions   uint64 // entries dropped due to capacity pressure
	Expirations uint64 // entries dropped due to TTL expiry
	Sets        uint64
	Deletes     uint64
}

// item is the internal cache record. expireAt is a unix-nano timestamp; a zero
// value means the entry never expires.
type item[K comparable, V any] struct {
	key      K
	value    V
	expireAt int64
	elem     *list.Element // position within the recency list
}

// Cache is a concurrency-safe TTL + LRU cache.
//
// The zero value is not usable; construct instances with New.
type Cache[K comparable, V any] struct {
	mu         sync.Mutex
	items      map[K]*item[K, V]
	recency    *list.List // front = most recently used, back = least
	capacity   int
	defaultTTL time.Duration
	clock      func() time.Time

	// counters
	hits, misses, evictions, expirations, sets, deletes uint64

	// janitor lifecycle
	stop    chan struct{}
	stopped bool
}

// New constructs a cache holding at most capacity entries with the provided
// default TTL. A non-positive capacity disables the size bound (entries are then
// only reclaimed by TTL). A non-positive defaultTTL means entries never expire
// unless an explicit per-entry TTL is supplied.
func New[K comparable, V any](capacity int, defaultTTL time.Duration) *Cache[K, V] {
	return &Cache[K, V]{
		items:      make(map[K]*item[K, V]),
		recency:    list.New(),
		capacity:   capacity,
		defaultTTL: defaultTTL,
		clock:      time.Now,
	}
}

// withClock overrides the time source. It is intended for deterministic tests.
func (c *Cache[K, V]) withClock(clock func() time.Time) *Cache[K, V] {
	c.mu.Lock()
	c.clock = clock
	c.mu.Unlock()
	return c
}

// Get returns the value stored under key and whether it was present and live.
// Accessing a live entry refreshes its recency. An expired entry is evicted and
// reported as a miss.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var zero V
	it, ok := c.items[key]
	if !ok {
		c.misses++
		return zero, false
	}
	if c.isExpiredLocked(it) {
		c.removeLocked(it)
		c.expirations++
		c.misses++
		return zero, false
	}
	c.recency.MoveToFront(it.elem)
	c.hits++
	return it.value, true
}

// Peek returns the value without updating recency or hit/miss counters. Expired
// entries are reported as absent but are not evicted.
func (c *Cache[K, V]) Peek(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var zero V
	it, ok := c.items[key]
	if !ok || c.isExpiredLocked(it) {
		return zero, false
	}
	return it.value, true
}

// Set stores value under key using the default TTL.
func (c *Cache[K, V]) Set(key K, value V) {
	c.SetWithTTL(key, value, c.defaultTTL)
}

// SetWithTTL stores value under key with an explicit TTL. A non-positive ttl
// stores the entry without expiry.
func (c *Cache[K, V]) SetWithTTL(key K, value V, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.sets++
	expireAt := int64(0)
	if ttl > 0 {
		expireAt = c.clock().Add(ttl).UnixNano()
	}
	if it, ok := c.items[key]; ok {
		it.value = value
		it.expireAt = expireAt
		c.recency.MoveToFront(it.elem)
		return
	}
	it := &item[K, V]{key: key, value: value, expireAt: expireAt}
	it.elem = c.recency.PushFront(it)
	c.items[key] = it
	c.evictIfNeededLocked()
}

// SetTTL updates the expiry of an existing live entry, returning whether the
// entry was found. It is used by the adaptive TTL manager to re-tune retention
// without touching the stored value.
func (c *Cache[K, V]) SetTTL(key K, ttl time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	it, ok := c.items[key]
	if !ok || c.isExpiredLocked(it) {
		return false
	}
	if ttl > 0 {
		it.expireAt = c.clock().Add(ttl).UnixNano()
	} else {
		it.expireAt = 0
	}
	return true
}

// Delete removes key from the cache, returning whether it was present.
func (c *Cache[K, V]) Delete(key K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	it, ok := c.items[key]
	if !ok {
		return false
	}
	c.removeLocked(it)
	c.deletes++
	return true
}

// DeleteWhere removes every entry whose key satisfies pred and returns the
// number of removed entries. It is used to drop all storage slots of a contract
// when the contract account is destroyed.
func (c *Cache[K, V]) DeleteWhere(pred func(K) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	removed := 0
	for k, it := range c.items {
		if pred(k) {
			c.removeLocked(it)
			c.deletes++
			removed++
		}
	}
	return removed
}

// Range invokes fn for every live entry. Iteration stops early if fn returns
// false. The callback must not call back into the cache to avoid deadlocks.
func (c *Cache[K, V]) Range(fn func(key K, value V) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for k, it := range c.items {
		if c.isExpiredLocked(it) {
			continue
		}
		if !fn(k, it.value) {
			return
		}
	}
}

// Len returns the number of entries currently held, including not-yet-reclaimed
// expired ones.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// Purge removes all entries.
func (c *Cache[K, V]) Purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[K]*item[K, V])
	c.recency.Init()
}

// Stats returns a snapshot of the cache counters.
func (c *Cache[K, V]) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Stats{
		Items:       len(c.items),
		Capacity:    c.capacity,
		Hits:        c.hits,
		Misses:      c.misses,
		Evictions:   c.evictions,
		Expirations: c.expirations,
		Sets:        c.sets,
		Deletes:     c.deletes,
	}
}

// cleanup reclaims expired entries and returns the number removed. It is invoked
// by the janitor and may also be called manually.
func (c *Cache[K, V]) cleanup() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	removed := 0
	// Entries carry heterogeneous TTLs, so every record is inspected.
	for _, it := range c.items {
		if c.isExpiredLocked(it) {
			c.removeLocked(it)
			c.expirations++
			removed++
		}
	}
	return removed
}

// StartJanitor launches a background goroutine that periodically reclaims
// expired entries. Calling it more than once, or with a non-positive interval,
// is a no-op. Stop terminates the goroutine.
func (c *Cache[K, V]) StartJanitor(interval time.Duration) {
	if interval <= 0 {
		return
	}
	c.mu.Lock()
	if c.stop != nil || c.stopped {
		c.mu.Unlock()
		return
	}
	c.stop = make(chan struct{})
	stop := c.stop
	c.mu.Unlock()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.cleanup()
			case <-stop:
				return
			}
		}
	}()
}

// Stop terminates the janitor goroutine if one is running.
func (c *Cache[K, V]) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil && !c.stopped {
		close(c.stop)
		c.stopped = true
	}
}

// isExpiredLocked reports whether the entry has passed its expiry. Callers must
// hold c.mu.
func (c *Cache[K, V]) isExpiredLocked(it *item[K, V]) bool {
	return it.expireAt != 0 && c.clock().UnixNano() >= it.expireAt
}

// removeLocked detaches an entry from both the map and recency list. Callers
// must hold c.mu.
func (c *Cache[K, V]) removeLocked(it *item[K, V]) {
	c.recency.Remove(it.elem)
	delete(c.items, it.key)
}

// evictIfNeededLocked drops least-recently-used entries until the cache is back
// within its capacity. Callers must hold c.mu.
func (c *Cache[K, V]) evictIfNeededLocked() {
	if c.capacity <= 0 {
		return
	}
	for len(c.items) > c.capacity {
		back := c.recency.Back()
		if back == nil {
			return
		}
		it := back.Value.(*item[K, V])
		c.removeLocked(it)
		c.evictions++
	}
}

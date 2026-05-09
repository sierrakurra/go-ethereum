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

package state

import (
	"sync"
	"sync/atomic"
	"time"
)

// CacheMetric accumulates access statistics for a single cached entity. The
// counters are updated on the hot read path, so they use atomic operations to
// avoid lock contention. LastAccess is stored as a unix-nano timestamp for the
// same reason.
type CacheMetric struct {
	Accesses   uint64
	Hits       uint64
	Misses     uint64
	Expired    uint64
	Sets       uint64
	Deletes    uint64
	LastAccess int64 // unix-nano; read/written atomically
}

// MetricSnapshot is an immutable copy of a CacheMetric used by the adaptive TTL
// manager when it analyses an observation window.
type MetricSnapshot struct {
	Accesses   uint64
	Hits       uint64
	Misses     uint64
	Expired    uint64
	Sets       uint64
	Deletes    uint64
	LastAccess time.Time
}

// HitRate returns the share of accesses that were served from the cache.
func (s MetricSnapshot) HitRate() float64 {
	if s.Accesses == 0 {
		return 0
	}
	return float64(s.Hits) / float64(s.Accesses)
}

// CacheMetricsStorage is a thread-safe registry of per-entity cache metrics.
//
// Only entities explicitly registered (typically the tracked prefetch targets
// from the configuration file) are measured. This keeps the hot read path cheap:
// an access to an untracked key performs a single map lookup under a read lock
// and returns immediately, while tracked keys are updated with atomics. Global
// hit/miss ratios are reported separately through the registered metrics meters.
type CacheMetricsStorage struct {
	mu      sync.RWMutex
	metrics map[string]*CacheMetric
	clock   func() time.Time
}

// NewCacheMetricsStorage constructs an empty metrics registry.
func NewCacheMetricsStorage() *CacheMetricsStorage {
	return &CacheMetricsStorage{
		metrics: make(map[string]*CacheMetric),
		clock:   time.Now,
	}
}

// Register starts tracking the provided key if it is not already tracked.
func (s *CacheMetricsStorage) Register(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.metrics[key]; !ok {
		s.metrics[key] = &CacheMetric{}
	}
}

// Unregister stops tracking the provided key.
func (s *CacheMetricsStorage) Unregister(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.metrics, key)
}

// lookup returns the metric for key, or nil if the key is not tracked.
func (s *CacheMetricsStorage) lookup(key string) *CacheMetric {
	s.mu.RLock()
	m := s.metrics[key]
	s.mu.RUnlock()
	return m
}

// RecordAccess records a cache access for key, distinguishing hits from misses.
// Untracked keys are ignored. The call is safe for concurrent use and allocation
// free for the common (untracked) case.
func (s *CacheMetricsStorage) RecordAccess(key string, hit bool) {
	m := s.lookup(key)
	if m == nil {
		return
	}
	atomic.AddUint64(&m.Accesses, 1)
	if hit {
		atomic.AddUint64(&m.Hits, 1)
	} else {
		atomic.AddUint64(&m.Misses, 1)
	}
	atomic.StoreInt64(&m.LastAccess, s.clock().UnixNano())
}

// RecordSet records that a value for key was written into the cache.
func (s *CacheMetricsStorage) RecordSet(key string) {
	if m := s.lookup(key); m != nil {
		atomic.AddUint64(&m.Sets, 1)
	}
}

// RecordDelete records that a value for key was invalidated.
func (s *CacheMetricsStorage) RecordDelete(key string) {
	if m := s.lookup(key); m != nil {
		atomic.AddUint64(&m.Deletes, 1)
	}
}

// RecordExpired records that a value for key expired due to TTL.
func (s *CacheMetricsStorage) RecordExpired(key string) {
	if m := s.lookup(key); m != nil {
		atomic.AddUint64(&m.Expired, 1)
	}
}

// Snapshot returns a consistent copy of the metric for key.
func (s *CacheMetricsStorage) Snapshot(key string) (MetricSnapshot, bool) {
	m := s.lookup(key)
	if m == nil {
		return MetricSnapshot{}, false
	}
	return snapshotMetric(m), true
}

// SnapshotAll returns a copy of every tracked metric keyed by entity key.
func (s *CacheMetricsStorage) SnapshotAll() map[string]MetricSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]MetricSnapshot, len(s.metrics))
	for k, m := range s.metrics {
		out[k] = snapshotMetric(m)
	}
	return out
}

// Reset zeroes all counters of every tracked metric while keeping the keys
// registered. It is invoked by the adaptive manager at the end of each analysis
// window so counters do not overflow and decisions are based on fresh data.
func (s *CacheMetricsStorage) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.metrics {
		atomic.StoreUint64(&m.Accesses, 0)
		atomic.StoreUint64(&m.Hits, 0)
		atomic.StoreUint64(&m.Misses, 0)
		atomic.StoreUint64(&m.Expired, 0)
		atomic.StoreUint64(&m.Sets, 0)
		atomic.StoreUint64(&m.Deletes, 0)
	}
}

// snapshotMetric atomically copies a metric into an immutable snapshot.
func snapshotMetric(m *CacheMetric) MetricSnapshot {
	last := atomic.LoadInt64(&m.LastAccess)
	var lastTime time.Time
	if last != 0 {
		lastTime = time.Unix(0, last)
	}
	return MetricSnapshot{
		Accesses:   atomic.LoadUint64(&m.Accesses),
		Hits:       atomic.LoadUint64(&m.Hits),
		Misses:     atomic.LoadUint64(&m.Misses),
		Expired:    atomic.LoadUint64(&m.Expired),
		Sets:       atomic.LoadUint64(&m.Sets),
		Deletes:    atomic.LoadUint64(&m.Deletes),
		LastAccess: lastTime,
	}
}

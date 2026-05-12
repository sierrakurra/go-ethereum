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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
)

// AdaptiveTTLConfig parameterizes the adaptive TTL controller. The factors are
// applied multiplicatively to the current TTL of each tracked entity once per
// analysis window, and the result is clamped to [MinTTL, MaxTTL].
type AdaptiveTTLConfig struct {
	AnalysisWindow time.Duration // how often the controller re-evaluates
	TargetHitRate  float64       // desired hit rate in [0,1]
	IncreaseFactor float64       // TTL multiplier when an entity is demanded but missing (>1)
	DecreaseFactor float64       // TTL multiplier when an entity is idle (<1)
	MinTTL         time.Duration // lower clamp for any adjusted TTL
	MaxTTL         time.Duration // upper clamp for any adjusted TTL
}

func (c AdaptiveTTLConfig) withDefaults() AdaptiveTTLConfig {
	if c.AnalysisWindow <= 0 {
		c.AnalysisWindow = 30 * time.Second
	}
	if c.TargetHitRate <= 0 || c.TargetHitRate > 1 {
		c.TargetHitRate = 0.9
	}
	if c.IncreaseFactor <= 1 {
		c.IncreaseFactor = 1.25
	}
	if c.DecreaseFactor <= 0 || c.DecreaseFactor >= 1 {
		c.DecreaseFactor = 0.75
	}
	if c.MinTTL <= 0 {
		c.MinTTL = 30 * time.Second
	}
	if c.MaxTTL <= 0 {
		c.MaxTTL = time.Hour
	}
	if c.MaxTTL < c.MinTTL {
		c.MaxTTL = c.MinTTL
	}
	return c
}

// AdaptiveTTLManager periodically analyses per-entity cache metrics and re-tunes
// the retention of tracked accounts and storage slots so that frequently-demanded
// entities are kept longer while idle ones are released to reclaim memory.
//
// It only adjusts entities that have been explicitly tracked (typically the
// prefetch targets), which keeps both the metrics hot path and the analysis pass
// cheap. The manager is safe for concurrent use.
type AdaptiveTTLManager struct {
	cache *StateCache
	cfg   AdaptiveTTLConfig

	mu       sync.Mutex
	accounts map[common.Address]time.Duration // tracked account -> current TTL
	slots    map[StorageSlotKey]time.Duration // tracked slot -> current TTL

	stop chan struct{}
	wg   sync.WaitGroup
}

// NewAdaptiveTTLManager constructs a manager bound to the given cache. The cache
// must have been created with a metrics store; otherwise the manager has nothing
// to analyse and Start is a no-op.
func NewAdaptiveTTLManager(cache *StateCache, cfg AdaptiveTTLConfig) *AdaptiveTTLManager {
	return &AdaptiveTTLManager{
		cache:    cache,
		cfg:      cfg.withDefaults(),
		accounts: make(map[common.Address]time.Duration),
		slots:    make(map[StorageSlotKey]time.Duration),
	}
}

// TrackAccount registers an account for adaptive tuning, seeded with baseTTL.
func (m *AdaptiveTTLManager) TrackAccount(addr common.Address, baseTTL time.Duration) {
	if baseTTL <= 0 {
		baseTTL = m.cache.Policy().AccountTTL(addr)
	}
	baseTTL = clampDuration(baseTTL, m.cfg.MinTTL, m.cfg.MaxTTL)

	m.mu.Lock()
	m.accounts[addr] = baseTTL
	m.mu.Unlock()

	if mt := m.cache.Metrics(); mt != nil {
		mt.Register(accountMetricKey(addr))
	}
	m.cache.Policy().SetAccountTTL(addr, baseTTL)
}

// TrackSlot registers a storage slot (addressed by slot-key hash) for adaptive
// tuning, seeded with baseTTL.
func (m *AdaptiveTTLManager) TrackSlot(key StorageSlotKey, baseTTL time.Duration) {
	if baseTTL <= 0 {
		baseTTL = m.cache.Policy().SlotTTL(key)
	}
	baseTTL = clampDuration(baseTTL, m.cfg.MinTTL, m.cfg.MaxTTL)

	m.mu.Lock()
	m.slots[key] = baseTTL
	m.mu.Unlock()

	if mt := m.cache.Metrics(); mt != nil {
		mt.Register(slotMetricKey(key))
	}
	m.cache.Policy().SetSlotTTL(key, baseTTL)
}

// TrackedCounts reports how many accounts and slots are under adaptive control.
func (m *AdaptiveTTLManager) TrackedCounts() (accounts, slots int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.accounts), len(m.slots)
}

// Start launches the background analysis loop. It is a no-op if the cache has no
// metrics store or if the manager is already running.
func (m *AdaptiveTTLManager) Start() {
	if m.cache.Metrics() == nil {
		return
	}
	m.mu.Lock()
	if m.stop != nil {
		m.mu.Unlock()
		return
	}
	m.stop = make(chan struct{})
	stop := m.stop
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(m.cfg.AnalysisWindow)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				m.analyze()
			case <-stop:
				return
			}
		}
	}()
}

// Stop terminates the analysis loop and waits for it to exit.
func (m *AdaptiveTTLManager) Stop() {
	m.mu.Lock()
	stop := m.stop
	m.stop = nil
	m.mu.Unlock()
	if stop != nil {
		close(stop)
		m.wg.Wait()
	}
}

// analyze runs a single observation window: it reads the accumulated metrics,
// adjusts every tracked entity's TTL, applies the new values to the policy and
// then resets the counters so the next window starts fresh.
func (m *AdaptiveTTLManager) analyze() {
	metrics := m.cache.Metrics()
	if metrics == nil {
		return
	}
	policy := m.cache.Policy()

	m.mu.Lock()
	defer m.mu.Unlock()

	var adjusted int
	for addr, cur := range m.accounts {
		snap, ok := metrics.Snapshot(accountMetricKey(addr))
		if !ok {
			continue
		}
		next := m.decide(cur, snap)
		if next != cur {
			m.accounts[addr] = next
			policy.SetAccountTTL(addr, next)
			adjusted++
		}
	}
	for key, cur := range m.slots {
		snap, ok := metrics.Snapshot(slotMetricKey(key))
		if !ok {
			continue
		}
		next := m.decide(cur, snap)
		if next != cur {
			m.slots[key] = next
			policy.SetSlotTTL(key, next)
			adjusted++
		}
	}

	metrics.Reset()
	if adjusted > 0 {
		log.Debug("Adaptive TTL window applied", "adjusted", adjusted,
			"accounts", len(m.accounts), "slots", len(m.slots))
	}
}

// decide computes the next TTL for an entity from its observation-window metrics.
//
//   - No accesses this window: the entity is idle; shrink its TTL toward MinTTL
//     to release memory sooner.
//   - Accessed but hit rate below target: the entity is demanded yet keeps being
//     missed (expired or evicted too early); grow its TTL toward MaxTTL.
//   - Accessed and hit rate at or above target: retention is adequate; leave it.
func (m *AdaptiveTTLManager) decide(cur time.Duration, s MetricSnapshot) time.Duration {
	switch {
	case s.Accesses == 0:
		return clampDuration(scaleDuration(cur, m.cfg.DecreaseFactor), m.cfg.MinTTL, m.cfg.MaxTTL)
	case s.HitRate() < m.cfg.TargetHitRate:
		return clampDuration(scaleDuration(cur, m.cfg.IncreaseFactor), m.cfg.MinTTL, m.cfg.MaxTTL)
	default:
		return clampDuration(cur, m.cfg.MinTTL, m.cfg.MaxTTL)
	}
}

func scaleDuration(d time.Duration, factor float64) time.Duration {
	return time.Duration(float64(d) * factor)
}

func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

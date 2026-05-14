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

package eth

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/ttlcache"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/log"
)

// errCacheDisabled is returned by the cache-control debug methods when the
// cross-block state cache has not been enabled on this node.
var errCacheDisabled = errors.New("cross-block state cache is not enabled")

// crossBlockCache returns the live cross-block cache or an error if disabled.
func (api *DebugAPI) crossBlockCache() (*state.StateCache, error) {
	cache := api.eth.blockchain.CrossBlockCache()
	if cache == nil {
		return nil, errCacheDisabled
	}
	return cache, nil
}

// cacheTierStats is the JSON-friendly projection of a single cache tier.
type cacheTierStats struct {
	Items       int     `json:"items"`
	Capacity    int     `json:"capacity"`
	Hits        uint64  `json:"hits"`
	Misses      uint64  `json:"misses"`
	HitRate     float64 `json:"hitRate"`
	Evictions   uint64  `json:"evictions"`
	Expirations uint64  `json:"expirations"`
	Sets        uint64  `json:"sets"`
	Deletes     uint64  `json:"deletes"`
}

func newCacheTierStats(s ttlcache.Stats) cacheTierStats {
	var hitRate float64
	if total := s.Hits + s.Misses; total > 0 {
		hitRate = float64(s.Hits) / float64(total)
	}
	return cacheTierStats{
		Items:       s.Items,
		Capacity:    s.Capacity,
		Hits:        s.Hits,
		Misses:      s.Misses,
		HitRate:     hitRate,
		Evictions:   s.Evictions,
		Expirations: s.Expirations,
		Sets:        s.Sets,
		Deletes:     s.Deletes,
	}
}

// CrossBlockCacheStatsResult is the response of debug_crossBlockCacheStats.
type CrossBlockCacheStatsResult struct {
	HeadRoot        common.Hash    `json:"headRoot"`
	Accounts        cacheTierStats `json:"accounts"`
	Codes           cacheTierStats `json:"codes"`
	Slots           cacheTierStats `json:"slots"`
	AdaptiveEnabled bool           `json:"adaptiveEnabled"`
	TrackedAccounts int            `json:"trackedAccounts"`
	TrackedSlots    int            `json:"trackedSlots"`
}

// CrossBlockCacheStats returns aggregate statistics for the cross-block state
// cache: per-tier occupancy, hit/miss counts and derived hit rate, capacity
// pressure (evictions), TTL expirations, and the number of adaptively-tracked
// entities. It is read-only.
func (api *DebugAPI) CrossBlockCacheStats() (*CrossBlockCacheStatsResult, error) {
	cache, err := api.crossBlockCache()
	if err != nil {
		return nil, err
	}
	stats := cache.Stats()
	res := &CrossBlockCacheStatsResult{
		HeadRoot: stats.HeadRoot,
		Accounts: newCacheTierStats(stats.Accounts),
		Codes:    newCacheTierStats(stats.Codes),
		Slots:    newCacheTierStats(stats.Slots),
	}
	if mgr := api.eth.adaptiveTTL; mgr != nil {
		res.AdaptiveEnabled = true
		res.TrackedAccounts, res.TrackedSlots = mgr.TrackedCounts()
	}
	return res, nil
}

// ResetCrossBlockCache purges every cached entry and re-anchors the cache to the
// current chain head. Use it to recover from suspected staleness or to obtain a
// clean baseline before a benchmark. It returns the root the cache is now
// anchored to.
func (api *DebugAPI) ResetCrossBlockCache() (common.Hash, error) {
	cache, err := api.crossBlockCache()
	if err != nil {
		return common.Hash{}, err
	}
	head := api.eth.blockchain.CurrentBlock()
	if head == nil {
		return common.Hash{}, errors.New("current block is unavailable")
	}
	cache.Reset(head.Root)
	log.Info("Cross-block cache reset via debug API", "root", head.Root)
	return head.Root, nil
}

// WarmCrossBlockCacheResult reports the outcome of an eager warm-up.
type WarmCrossBlockCacheResult struct {
	Accounts   int `json:"accounts"`
	Codes      int `json:"codes"`
	Slots      int `json:"slots"`
	ReadErrors int `json:"readErrors"`
}

// WarmCrossBlockCache eagerly loads the given account, its contract code (when
// any), and the listed storage slots into the cross-block cache by reading them
// through the cache-backed reader anchored at the cache head. Slots are the raw
// (pre-hash) 32-byte keys.
func (api *DebugAPI) WarmCrossBlockCache(addr common.Address, slots []common.Hash) (*WarmCrossBlockCacheResult, error) {
	if _, err := api.crossBlockCache(); err != nil {
		return nil, err
	}
	stats, err := api.eth.blockchain.WarmCrossBlockCache(addr, slots)
	if err != nil {
		return nil, err
	}
	log.Info("Cross-block cache warmed via debug API",
		"addr", addr, "accounts", stats.Accounts, "codes", stats.Codes, "slots", stats.Slots)
	return &WarmCrossBlockCacheResult{
		Accounts:   stats.Accounts,
		Codes:      stats.Codes,
		Slots:      stats.Slots,
		ReadErrors: stats.ReadErrors,
	}, nil
}

// InvalidateCrossBlockCacheAccount evicts the account and all of its cached
// storage slots, forcing the next read to repopulate from the trie. It mirrors
// the point-invalidation performed automatically on a self-destruct.
func (api *DebugAPI) InvalidateCrossBlockCacheAccount(addr common.Address) error {
	cache, err := api.crossBlockCache()
	if err != nil {
		return err
	}
	cache.InvalidateAccount(addr)
	return nil
}

// InvalidateCrossBlockCacheSlot evicts a single storage slot identified by its
// raw (pre-hash) key.
func (api *DebugAPI) InvalidateCrossBlockCacheSlot(addr common.Address, slot common.Hash) error {
	cache, err := api.crossBlockCache()
	if err != nil {
		return err
	}
	cache.InvalidateSlot(addr, slot)
	return nil
}

// PrefetchConfig returns the active prefetch / adaptive-TTL configuration as it
// currently resides in memory.
func (api *DebugAPI) PrefetchConfig() (*PrefetchConfig, error) {
	if api.eth.prefetchStore == nil {
		return nil, errors.New("prefetch config store is not initialized")
	}
	return api.eth.prefetchStore.Config(), nil
}

// AddPrefetchEntry inserts or replaces the prefetch entry for addr and persists
// the updated configuration to disk. slots are the raw (pre-hash) keys to warm.
// The freshly stored configuration is returned.
func (api *DebugAPI) AddPrefetchEntry(addr common.Address, warmCode bool, slots []common.Hash) (*PrefetchConfig, error) {
	if api.eth.prefetchStore == nil {
		return nil, errors.New("prefetch config store is not initialized")
	}
	entry := PrefetchConfigEntry{
		Address:  addr.Hex(),
		WarmCode: &warmCode,
	}
	for _, s := range slots {
		entry.Slots = append(entry.Slots, PrefetchSlot{Address: s.Hex()})
	}
	cfg, err := api.eth.prefetchStore.AddEntry(entry)
	if err != nil {
		return nil, err
	}
	log.Info("Prefetch entry added via debug API", "addr", addr, "slots", len(slots), "version", cfg.Version)
	return cfg, nil
}

// RemovePrefetchEntry deletes the prefetch entry for addr and persists the
// change. The boolean reports whether an entry existed.
func (api *DebugAPI) RemovePrefetchEntry(addr common.Address) (bool, error) {
	if api.eth.prefetchStore == nil {
		return false, errors.New("prefetch config store is not initialized")
	}
	cfg, removed, err := api.eth.prefetchStore.RemoveEntry(addr)
	if err != nil {
		return false, err
	}
	if removed {
		log.Info("Prefetch entry removed via debug API", "addr", addr, "version", cfg.Version)
	}
	return removed, nil
}

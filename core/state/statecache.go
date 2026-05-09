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
	"github.com/ethereum/go-ethereum/common/ttlcache"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// StorageSlotKey identifies a single storage slot in the slot cache. The slot is
// addressed by the keccak256 hash of its raw key so that committed state diffs
// (which carry slot-key hashes) can invalidate or update the entry directly.
type StorageSlotKey struct {
	Contract common.Address
	SlotHash common.Hash
}

// Default sizing and retention values for the cross-block cache. They are tuned
// for an archive/RPC node serving repeated reads of hot contracts; all of them
// can be overridden through StateCacheConfig.
const (
	defaultAccountCapacity = 1 << 20 // ~1M accounts
	defaultCodeCapacity    = 1 << 16 // ~64K distinct code blobs
	defaultSlotCapacity    = 1 << 22 // ~4M storage slots

	defaultAccountTTL    = 10 * time.Minute
	defaultCodeTTL       = 30 * time.Minute
	defaultSlotTTL       = 5 * time.Minute
	defaultJanitorPeriod = 1 * time.Minute
)

// StateCacheConfig parameterizes a StateCache. A zero value is valid; any
// non-positive field falls back to the package default.
type StateCacheConfig struct {
	AccountCapacity int
	CodeCapacity    int
	SlotCapacity    int

	AccountTTL      time.Duration
	CodeTTL         time.Duration
	SlotTTL         time.Duration
	JanitorInterval time.Duration
}

func (c StateCacheConfig) withDefaults() StateCacheConfig {
	if c.AccountCapacity <= 0 {
		c.AccountCapacity = defaultAccountCapacity
	}
	if c.CodeCapacity <= 0 {
		c.CodeCapacity = defaultCodeCapacity
	}
	if c.SlotCapacity <= 0 {
		c.SlotCapacity = defaultSlotCapacity
	}
	if c.AccountTTL <= 0 {
		c.AccountTTL = defaultAccountTTL
	}
	if c.CodeTTL <= 0 {
		c.CodeTTL = defaultCodeTTL
	}
	if c.SlotTTL <= 0 {
		c.SlotTTL = defaultSlotTTL
	}
	if c.JanitorInterval <= 0 {
		c.JanitorInterval = defaultJanitorPeriod
	}
	return c
}

// TTLPolicy resolves the time-to-live applied to a freshly cached entry. It holds
// a baseline TTL per entity class plus optional per-entity overrides that the
// adaptive manager re-tunes at runtime. All methods are safe for concurrent use.
type TTLPolicy struct {
	mu sync.RWMutex

	accountTTL time.Duration
	codeTTL    time.Duration
	slotTTL    time.Duration

	accountOverrides map[common.Address]time.Duration
	slotOverrides    map[StorageSlotKey]time.Duration
}

// NewTTLPolicy constructs a policy with the provided baseline TTLs.
func NewTTLPolicy(accountTTL, codeTTL, slotTTL time.Duration) *TTLPolicy {
	return &TTLPolicy{
		accountTTL:       accountTTL,
		codeTTL:          codeTTL,
		slotTTL:          slotTTL,
		accountOverrides: make(map[common.Address]time.Duration),
		slotOverrides:    make(map[StorageSlotKey]time.Duration),
	}
}

// AccountTTL returns the TTL for the given account, honoring any override.
func (p *TTLPolicy) AccountTTL(addr common.Address) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if ttl, ok := p.accountOverrides[addr]; ok {
		return ttl
	}
	return p.accountTTL
}

// CodeTTL returns the baseline code TTL.
func (p *TTLPolicy) CodeTTL() time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.codeTTL
}

// SlotTTL returns the TTL for the given slot, honoring any override.
func (p *TTLPolicy) SlotTTL(key StorageSlotKey) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if ttl, ok := p.slotOverrides[key]; ok {
		return ttl
	}
	return p.slotTTL
}

// SetAccountTTL installs (or, with a non-positive value, removes) a per-account
// TTL override.
func (p *TTLPolicy) SetAccountTTL(addr common.Address, ttl time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ttl <= 0 {
		delete(p.accountOverrides, addr)
		return
	}
	p.accountOverrides[addr] = ttl
}

// SetSlotTTL installs (or, with a non-positive value, removes) a per-slot TTL
// override.
func (p *TTLPolicy) SetSlotTTL(key StorageSlotKey, ttl time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ttl <= 0 {
		delete(p.slotOverrides, key)
		return
	}
	p.slotOverrides[key] = ttl
}

// StateCacheStats is an aggregate snapshot of the three underlying caches.
type StateCacheStats struct {
	HeadRoot common.Hash
	Accounts ttlcache.Stats
	Codes    ttlcache.Stats
	Slots    ttlcache.Stats
}

// StateCache is a cross-block, TTL-bounded cache of state entities anchored to a
// single head state root. It serves reads only for the root it currently tracks;
// when a new block is committed its Apply method advances the head and performs
// point invalidation driven by the block's StateChangeSet, so entries untouched
// by the block survive across blocks instead of being discarded.
//
// All exported methods are safe for concurrent use.
type StateCache struct {
	mu       sync.RWMutex // guards headRoot and serializes Apply against reads
	headRoot common.Hash

	accounts *ttlcache.Cache[common.Address, *types.StateAccount]
	codes    *ttlcache.Cache[common.Hash, []byte]
	slots    *ttlcache.Cache[StorageSlotKey, common.Hash]

	policy  *TTLPolicy
	metrics *CacheMetricsStorage
}

// NewStateCache constructs a cache from the supplied configuration. The optional
// metrics store, when non-nil, records per-entity access statistics used by the
// adaptive TTL manager.
func NewStateCache(cfg StateCacheConfig, metrics *CacheMetricsStorage) *StateCache {
	cfg = cfg.withDefaults()
	sc := &StateCache{
		accounts: ttlcache.New[common.Address, *types.StateAccount](cfg.AccountCapacity, cfg.AccountTTL),
		codes:    ttlcache.New[common.Hash, []byte](cfg.CodeCapacity, cfg.CodeTTL),
		slots:    ttlcache.New[StorageSlotKey, common.Hash](cfg.SlotCapacity, cfg.SlotTTL),
		policy:   NewTTLPolicy(cfg.AccountTTL, cfg.CodeTTL, cfg.SlotTTL),
		metrics:  metrics,
	}
	sc.accounts.StartJanitor(cfg.JanitorInterval)
	sc.codes.StartJanitor(cfg.JanitorInterval)
	sc.slots.StartJanitor(cfg.JanitorInterval)
	return sc
}

// Policy exposes the mutable TTL policy so the adaptive manager can re-tune it.
func (sc *StateCache) Policy() *TTLPolicy { return sc.policy }

// Metrics exposes the per-entity metrics store, or nil if metrics are disabled.
func (sc *StateCache) Metrics() *CacheMetricsStorage { return sc.metrics }

// HeadRoot returns the state root the cache currently serves.
func (sc *StateCache) HeadRoot() common.Hash {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	return sc.headRoot
}

// Stop terminates the background janitors. It should be called on shutdown.
func (sc *StateCache) Stop() {
	sc.accounts.Stop()
	sc.codes.Stop()
	sc.slots.Stop()
}

// GetAccount returns the cached account for addr if and only if the cache head
// matches root. The boolean reports a cache hit; a hit with a nil account is a
// valid negative entry (the account is known not to exist at this root).
func (sc *StateCache) GetAccount(root common.Hash, addr common.Address) (*types.StateAccount, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if sc.headRoot != root {
		return nil, false
	}
	acct, ok := sc.accounts.Get(addr)
	if sc.metrics != nil {
		sc.metrics.RecordAccess(accountMetricKey(addr), ok)
	}
	return acct, ok
}

// SetAccount stores acct for addr, but only while the cache still tracks root.
// This guards against a late write racing past an intervening Apply.
func (sc *StateCache) SetAccount(root common.Hash, addr common.Address, acct *types.StateAccount) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if sc.headRoot != root {
		return
	}
	sc.accounts.SetWithTTL(addr, acct, sc.policy.AccountTTL(addr))
	if sc.metrics != nil {
		sc.metrics.RecordSet(accountMetricKey(addr))
	}
}

// GetCode returns the cached code blob for codeHash. Code is content-addressed
// and therefore valid regardless of the head root, so no root check is applied.
func (sc *StateCache) GetCode(codeHash common.Hash) ([]byte, bool) {
	return sc.codes.Get(codeHash)
}

// SetCode caches a code blob under its content hash.
func (sc *StateCache) SetCode(codeHash common.Hash, blob []byte) {
	sc.codes.SetWithTTL(codeHash, blob, sc.policy.CodeTTL())
}

// GetSlot returns the cached value of the storage slot identified by the raw slot
// key, but only while the cache tracks root.
func (sc *StateCache) GetSlot(root common.Hash, contract common.Address, slot common.Hash) (common.Hash, bool) {
	key := StorageSlotKey{Contract: contract, SlotHash: crypto.Keccak256Hash(slot.Bytes())}
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if sc.headRoot != root {
		return common.Hash{}, false
	}
	value, ok := sc.slots.Get(key)
	if sc.metrics != nil {
		sc.metrics.RecordAccess(slotMetricKey(key), ok)
	}
	return value, ok
}

// SetSlot caches the value of the storage slot identified by the raw slot key,
// but only while the cache tracks root.
func (sc *StateCache) SetSlot(root common.Hash, contract common.Address, slot common.Hash, value common.Hash) {
	key := StorageSlotKey{Contract: contract, SlotHash: crypto.Keccak256Hash(slot.Bytes())}
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if sc.headRoot != root {
		return
	}
	sc.slots.SetWithTTL(key, value, sc.policy.SlotTTL(key))
	if sc.metrics != nil {
		sc.metrics.RecordSet(slotMetricKey(key))
	}
}

// Reset clears every entry and re-anchors the cache to root. It is used to
// initialize the cache against the current chain head, or to recover from a
// detected divergence.
func (sc *StateCache) Reset(root common.Hash) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.purgeLocked()
	sc.headRoot = root
}

// purgeLocked drops all entries. Callers must hold sc.mu for writing.
func (sc *StateCache) purgeLocked() {
	sc.accounts.Purge()
	sc.codes.Purge()
	sc.slots.Purge()
}

// Apply advances the cache head using a committed block's change set, performing
// point invalidation: only the entities touched by the block are updated or
// dropped, while everything else stays warm.
//
// Correctness rules:
//   - The cache only serves a root if it equals headRoot, so a read can never
//     observe a partially-applied block: Apply holds the write lock for the whole
//     transition and readers take the read lock.
//   - If the change set does not chain onto the current head (cs.OriginRoot !=
//     headRoot), the cache has diverged from the canonical chain (a reorg or a
//     skipped block); the entire cache is purged and re-anchored to cs.Root.
//   - An uninitialized cache (zero headRoot) adopts cs.Root after applying.
func (sc *StateCache) Apply(cs *StateChangeSet) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	if sc.headRoot != (common.Hash{}) && sc.headRoot != cs.OriginRoot {
		// The cache is no longer in sync with the canonical chain; discard it
		// rather than risk serving stale state, then adopt the new head.
		sc.purgeLocked()
		sc.headRoot = cs.Root
		return
	}

	for addr, change := range cs.Accounts {
		switch {
		case change.Deleted:
			sc.accounts.Delete(addr)
			// Destroying a contract wipes its entire storage trie; drop every
			// cached slot belonging to it.
			sc.slots.DeleteWhere(func(k StorageSlotKey) bool { return k.Contract == addr })
			if sc.metrics != nil {
				sc.metrics.RecordDelete(accountMetricKey(addr))
			}
		case change.NewAccount != nil:
			sc.accounts.SetWithTTL(addr, change.NewAccount, sc.policy.AccountTTL(addr))
		default:
			// New value unknown; invalidate to force a fresh read.
			sc.accounts.Delete(addr)
		}
	}

	for _, change := range cs.Codes {
		switch {
		case change.Deleted:
			sc.codes.Delete(change.CodeHash)
		case len(change.Blob) > 0:
			sc.codes.SetWithTTL(change.CodeHash, change.Blob, sc.policy.CodeTTL())
		}
	}

	for _, change := range cs.Slots {
		key := StorageSlotKey{Contract: change.Contract, SlotHash: change.SlotHash}
		if change.Deleted {
			sc.slots.Delete(key)
			if sc.metrics != nil {
				sc.metrics.RecordDelete(slotMetricKey(key))
			}
		} else {
			sc.slots.SetWithTTL(key, change.NewValue, sc.policy.SlotTTL(key))
		}
	}

	sc.headRoot = cs.Root
}

// InvalidateAccount drops the cached account for addr together with every cached
// slot belonging to it, mirroring the effect of a contract self-destruct. It is
// intended for operator-driven cache control and is safe for concurrent use.
func (sc *StateCache) InvalidateAccount(addr common.Address) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.accounts.Delete(addr) && sc.metrics != nil {
		sc.metrics.RecordDelete(accountMetricKey(addr))
	}
	sc.slots.DeleteWhere(func(k StorageSlotKey) bool { return k.Contract == addr })
}

// InvalidateSlot drops the cached value of a single storage slot, identified by
// the raw (pre-hash) slot key. It is safe for concurrent use.
func (sc *StateCache) InvalidateSlot(contract common.Address, slot common.Hash) {
	key := StorageSlotKey{Contract: contract, SlotHash: crypto.Keccak256Hash(slot.Bytes())}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.slots.Delete(key) && sc.metrics != nil {
		sc.metrics.RecordDelete(slotMetricKey(key))
	}
}

// Stats returns an aggregate snapshot of the underlying caches.
func (sc *StateCache) Stats() StateCacheStats {
	return StateCacheStats{
		HeadRoot: sc.HeadRoot(),
		Accounts: sc.accounts.Stats(),
		Codes:    sc.codes.Stats(),
		Slots:    sc.slots.Stats(),
	}
}

// accountMetricKey derives the metrics-store key for an account.
func accountMetricKey(addr common.Address) string {
	return "acct:" + addr.Hex()
}

// slotMetricKey derives the metrics-store key for a storage slot.
func slotMetricKey(key StorageSlotKey) string {
	return "slot:" + key.Contract.Hex() + ":" + key.SlotHash.Hex()
}

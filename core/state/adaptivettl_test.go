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
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestAdaptiveTTLGrowsOnLowHitRate(t *testing.T) {
	metrics := NewCacheMetricsStorage()
	c := NewStateCache(StateCacheConfig{SlotTTL: time.Minute}, metrics)
	t.Cleanup(c.Stop)

	mgr := NewAdaptiveTTLManager(c, AdaptiveTTLConfig{
		AnalysisWindow: time.Hour, // we drive analyze() manually
		TargetHitRate:  0.9,
		IncreaseFactor: 2.0,
		DecreaseFactor: 0.5,
		MinTTL:         time.Second,
		MaxTTL:         time.Hour,
	})
	contract := common.HexToAddress("0xc0")
	key := StorageSlotKey{Contract: contract, SlotHash: crypto.Keccak256Hash(common.HexToHash("0x1").Bytes())}
	mgr.TrackSlot(key, 2*time.Minute)

	// Many accesses, mostly misses -> demanded but under-retained -> TTL grows.
	mkey := slotMetricKey(key)
	for i := 0; i < 8; i++ {
		metrics.RecordAccess(mkey, false)
	}
	metrics.RecordAccess(mkey, true)

	before := c.Policy().SlotTTL(key)
	mgr.analyze()
	after := c.Policy().SlotTTL(key)

	if after <= before {
		t.Fatalf("expected TTL to grow on low hit rate: before=%s after=%s", before, after)
	}
}

func TestAdaptiveTTLShrinksWhenIdle(t *testing.T) {
	metrics := NewCacheMetricsStorage()
	c := NewStateCache(StateCacheConfig{SlotTTL: time.Minute}, metrics)
	t.Cleanup(c.Stop)

	mgr := NewAdaptiveTTLManager(c, AdaptiveTTLConfig{
		AnalysisWindow: time.Hour,
		TargetHitRate:  0.9,
		IncreaseFactor: 2.0,
		DecreaseFactor: 0.5,
		MinTTL:         time.Second,
		MaxTTL:         time.Hour,
	})
	contract := common.HexToAddress("0xc0")
	key := StorageSlotKey{Contract: contract, SlotHash: crypto.Keccak256Hash(common.HexToHash("0x1").Bytes())}
	mgr.TrackSlot(key, 4*time.Minute)

	// No accesses recorded this window -> idle -> TTL shrinks toward MinTTL.
	before := c.Policy().SlotTTL(key)
	mgr.analyze()
	after := c.Policy().SlotTTL(key)

	if after >= before {
		t.Fatalf("expected TTL to shrink when idle: before=%s after=%s", before, after)
	}
}

func TestAdaptiveTTLRespectsClamp(t *testing.T) {
	metrics := NewCacheMetricsStorage()
	c := NewStateCache(StateCacheConfig{}, metrics)
	t.Cleanup(c.Stop)

	mgr := NewAdaptiveTTLManager(c, AdaptiveTTLConfig{
		AnalysisWindow: time.Hour,
		TargetHitRate:  0.9,
		IncreaseFactor: 10.0,
		DecreaseFactor: 0.5,
		MinTTL:         time.Second,
		MaxTTL:         2 * time.Minute,
	})
	contract := common.HexToAddress("0xc0")
	key := StorageSlotKey{Contract: contract, SlotHash: crypto.Keccak256Hash(common.HexToHash("0x1").Bytes())}
	mgr.TrackSlot(key, 90*time.Second)

	mkey := slotMetricKey(key)
	for i := 0; i < 10; i++ {
		metrics.RecordAccess(mkey, false)
	}
	mgr.analyze()
	if got := c.Policy().SlotTTL(key); got > 2*time.Minute {
		t.Fatalf("TTL must be clamped to MaxTTL, got %s", got)
	}
}

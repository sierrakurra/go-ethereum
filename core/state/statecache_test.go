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

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

func testCache(t *testing.T) *StateCache {
	t.Helper()
	c := NewStateCache(StateCacheConfig{}, nil)
	t.Cleanup(c.Stop)
	return c
}

func acct(nonce uint64, bal uint64) *types.StateAccount {
	a := types.NewEmptyStateAccount()
	a.Nonce = nonce
	a.Balance = uint256.NewInt(bal)
	return a
}

func TestStateCacheRootGating(t *testing.T) {
	c := testCache(t)
	r1 := common.HexToHash("0x01")
	r2 := common.HexToHash("0x02")
	addr := common.HexToAddress("0xaa")

	c.Reset(r1)
	c.SetAccount(r1, addr, acct(1, 100))

	if a, ok := c.GetAccount(r1, addr); !ok || a.Nonce != 1 {
		t.Fatalf("expected hit at head root, got ok=%v", ok)
	}
	// A read against a different root must miss even though the entry exists.
	if _, ok := c.GetAccount(r2, addr); ok {
		t.Fatalf("read against non-head root must miss")
	}
	// A write against a stale root must be dropped.
	c.SetAccount(r2, addr, acct(9, 9))
	if a, ok := c.GetAccount(r1, addr); !ok || a.Nonce != 1 {
		t.Fatalf("stale-root write must not overwrite head entry")
	}
}

func TestStateCacheApplyPointInvalidation(t *testing.T) {
	c := testCache(t)
	r1 := common.HexToHash("0x01")
	r2 := common.HexToHash("0x02")
	a1 := common.HexToAddress("0xa1")
	a2 := common.HexToAddress("0xa2")

	c.Reset(r1)
	c.SetAccount(r1, a1, acct(1, 100))
	c.SetAccount(r1, a2, acct(1, 200))

	// Block r1->r2 changes only a1.
	cs := &StateChangeSet{
		OriginRoot: r1,
		Root:       r2,
		Accounts: map[common.Address]*AccountChange{
			a1: {Address: a1, NewAccount: acct(2, 150), BalanceChanged: true, NonceChanged: true},
		},
	}
	c.Apply(cs)

	if c.HeadRoot() != r2 {
		t.Fatalf("head root should advance to r2, got %s", c.HeadRoot())
	}
	// a1 updated in place to the new value, readable at the new root.
	if a, ok := c.GetAccount(r2, a1); !ok || a.Nonce != 2 {
		t.Fatalf("a1 should be updated in place, ok=%v", ok)
	}
	// a2 untouched by the block survives across the block boundary.
	if a, ok := c.GetAccount(r2, a2); !ok || a.Balance.Uint64() != 200 {
		t.Fatalf("a2 should survive untouched, ok=%v", ok)
	}
}

func TestStateCacheApplyDeleteWipesSlots(t *testing.T) {
	c := testCache(t)
	r1 := common.HexToHash("0x01")
	r2 := common.HexToHash("0x02")
	contract := common.HexToAddress("0xc0")
	slot := common.HexToHash("0x07")

	c.Reset(r1)
	c.SetAccount(r1, contract, acct(1, 0))
	c.SetSlot(r1, contract, slot, common.HexToHash("0xdead"))

	if _, ok := c.GetSlot(r1, contract, slot); !ok {
		t.Fatalf("slot should be cached before delete")
	}
	cs := &StateChangeSet{
		OriginRoot: r1,
		Root:       r2,
		Accounts: map[common.Address]*AccountChange{
			contract: {Address: contract, Deleted: true},
		},
	}
	c.Apply(cs)

	if _, ok := c.GetAccount(r2, contract); ok {
		t.Fatalf("deleted account must be evicted")
	}
	if _, ok := c.GetSlot(r2, contract, slot); ok {
		t.Fatalf("destroying a contract must wipe its cached slots")
	}
}

func TestStateCacheReorgPurge(t *testing.T) {
	c := testCache(t)
	r1 := common.HexToHash("0x01")
	r2 := common.HexToHash("0x02")
	rX := common.HexToHash("0xff")
	addr := common.HexToAddress("0xaa")

	c.Reset(r1)
	c.SetAccount(r1, addr, acct(1, 100))

	// A change set that does not chain onto the current head triggers a purge.
	cs := &StateChangeSet{
		OriginRoot: rX, // != head r1
		Root:       r2,
		Accounts: map[common.Address]*AccountChange{
			addr: {Address: addr, NewAccount: acct(5, 500)},
		},
	}
	c.Apply(cs)

	if c.HeadRoot() != r2 {
		t.Fatalf("head should adopt r2 after purge, got %s", c.HeadRoot())
	}
	// The diverged value must NOT have been applied; the cache is empty.
	if _, ok := c.GetAccount(r2, addr); ok {
		t.Fatalf("cache must be purged on divergence, not point-updated")
	}
}

func TestStateCacheSlotUpdateInPlace(t *testing.T) {
	c := testCache(t)
	r1 := common.HexToHash("0x01")
	r2 := common.HexToHash("0x02")
	contract := common.HexToAddress("0xc0")
	slot := common.HexToHash("0x07")
	slotHash := crypto.Keccak256Hash(slot.Bytes())

	c.Reset(r1)
	c.SetSlot(r1, contract, slot, common.HexToHash("0x01"))

	cs := &StateChangeSet{
		OriginRoot: r1,
		Root:       r2,
		Slots: []SlotChange{
			{Contract: contract, SlotHash: slotHash, NewValue: common.HexToHash("0x02")},
		},
	}
	c.Apply(cs)

	if v, ok := c.GetSlot(r2, contract, slot); !ok || v != common.HexToHash("0x02") {
		t.Fatalf("slot should be updated in place, got v=%s ok=%v", v.Hex(), ok)
	}
}

func TestChangeSetFromStateUpdate(t *testing.T) {
	a1 := common.HexToAddress("0xa1")
	r1 := common.HexToHash("0x01")
	r2 := common.HexToHash("0x02")

	// Build a new account and encode it to slim RLP as the committed value.
	newAcct := acct(3, 300)
	slim := types.SlimAccountRLP(*newAcct)

	su := &stateUpdate{
		originRoot:     r1,
		root:           r2,
		blockNumber:    7,
		accounts:       map[common.Hash][]byte{crypto.Keccak256Hash(a1.Bytes()): slim},
		accountsOrigin: map[common.Address][]byte{a1: nil}, // freshly created
	}
	cs := su.changeSet()

	if cs.OriginRoot != r1 || cs.Root != r2 || cs.BlockNumber != 7 {
		t.Fatalf("change set roots/number mismatch")
	}
	ch, ok := cs.Accounts[a1]
	if !ok {
		t.Fatalf("expected an account change for a1")
	}
	if !ch.Created {
		t.Fatalf("a1 had nil origin, should be marked Created")
	}
	if ch.NewAccount == nil || ch.NewAccount.Nonce != 3 || ch.NewAccount.Balance.Uint64() != 300 {
		t.Fatalf("decoded new account mismatch: %+v", ch.NewAccount)
	}
}

func TestStateCacheInvalidateAccountWipesSlots(t *testing.T) {
	c := testCache(t)
	r := common.HexToHash("0x01")
	addr := common.HexToAddress("0xaa")
	other := common.HexToAddress("0xbb")
	slot := common.HexToHash("0x07")

	c.Reset(r)
	c.SetAccount(r, addr, acct(1, 100))
	c.SetSlot(r, addr, slot, common.HexToHash("0xdead"))
	c.SetAccount(r, other, acct(2, 200))

	c.InvalidateAccount(addr)

	if _, ok := c.GetAccount(r, addr); ok {
		t.Fatalf("invalidated account must miss")
	}
	if _, ok := c.GetSlot(r, addr, slot); ok {
		t.Fatalf("slots of invalidated account must be wiped")
	}
	if _, ok := c.GetAccount(r, other); !ok {
		t.Fatalf("unrelated account must survive invalidation")
	}
}

func TestStateCacheInvalidateSlot(t *testing.T) {
	c := testCache(t)
	r := common.HexToHash("0x01")
	addr := common.HexToAddress("0xaa")
	s1 := common.HexToHash("0x07")
	s2 := common.HexToHash("0x08")

	c.Reset(r)
	c.SetSlot(r, addr, s1, common.HexToHash("0x1111"))
	c.SetSlot(r, addr, s2, common.HexToHash("0x2222"))

	c.InvalidateSlot(addr, s1)

	if _, ok := c.GetSlot(r, addr, s1); ok {
		t.Fatalf("invalidated slot must miss")
	}
	if v, ok := c.GetSlot(r, addr, s2); !ok || v != common.HexToHash("0x2222") {
		t.Fatalf("sibling slot must survive single-slot invalidation")
	}
}

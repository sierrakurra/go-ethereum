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
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
)

// AccountChange describes how a single account was mutated within a block. It is
// the per-account unit consumed by the cross-block cache to perform point
// invalidation instead of dropping the entire cache on every new block.
type AccountChange struct {
	Address        common.Address
	Deleted        bool                // the account was destroyed in this block
	BalanceChanged bool                // the balance differs from the previous value
	NonceChanged   bool                // the nonce differs from the previous value
	CodeChanged    bool                // the code hash differs from the previous value
	Created        bool                // the account did not exist before this block
	NewAccount     *types.StateAccount // the post-block account, nil when deleted
}

// CodeChange describes a contract code mutation. Codes are content-addressed, so
// the cache is keyed by code hash; the blob is carried for proactive warming.
type CodeChange struct {
	Address  common.Address
	CodeHash common.Hash
	Blob     []byte
	Created  bool // freshly deployed code
	Deleted  bool // owning account was destroyed
}

// SlotChange describes a single storage slot mutation. SlotHash is the keccak256
// of the raw slot key, matching the keying used by the slot cache so that an
// update can be applied or invalidated in place.
type SlotChange struct {
	Contract common.Address
	SlotHash common.Hash
	Deleted  bool        // the slot was cleared (zero value)
	NewValue common.Hash // the post-block value, zero when deleted
}

// StateChangeSet is the structured output of the EVM change analyzer: the full
// set of account, code and storage mutations produced by executing one block,
// together with the roots that bracket the transition. The cross-block cache
// applies a change set to advance its head from OriginRoot to Root while keeping
// every still-valid entry warm.
type StateChangeSet struct {
	OriginRoot  common.Hash
	Root        common.Hash
	BlockNumber uint64

	Accounts map[common.Address]*AccountChange
	Codes    map[common.Address]*CodeChange
	Slots    []SlotChange
}

// Empty reports whether the change set carries no mutations. An empty set still
// advances the cache head when applied.
func (cs *StateChangeSet) Empty() bool {
	return len(cs.Accounts) == 0 && len(cs.Codes) == 0 && len(cs.Slots) == 0
}

// changeSet converts a committed stateUpdate into a StateChangeSet. It runs after
// the block has been written, so all values are final (post-rollback) diffs.
//
// The conversion decodes the slim-RLP account values and prefix-zero-trimmed slot
// values eagerly so that the cache apply path is a sequence of cheap map writes.
func (sc *stateUpdate) changeSet() *StateChangeSet {
	out := &StateChangeSet{
		OriginRoot:  sc.originRoot,
		Root:        sc.root,
		BlockNumber: sc.blockNumber,
		Accounts:    make(map[common.Address]*AccountChange, len(sc.accountsOrigin)),
		Codes:       make(map[common.Address]*CodeChange, len(sc.codes)),
	}

	// Build a reverse index from account-hash to address. Every account whose
	// storage changed is also present in accountsOrigin (its storage root, and
	// therefore the account, is rewritten), so this index covers all storage
	// mutations as well.
	hashToAddr := make(map[common.Hash]common.Address, len(sc.accountsOrigin))

	for addr, origin := range sc.accountsOrigin {
		addrHash := crypto.Keccak256Hash(addr.Bytes())
		hashToAddr[addrHash] = addr

		change := &AccountChange{Address: addr}

		// Decode the previous account state, if any.
		var prev *types.StateAccount
		if len(origin) > 0 {
			if acct, err := types.FullAccount(origin); err == nil {
				prev = acct
			}
		} else {
			change.Created = true
		}

		// Resolve the post-block account value. A nil blob marks a deletion.
		newBlob, present := sc.accounts[addrHash]
		if !present || newBlob == nil {
			change.Deleted = true
			out.Accounts[addr] = change
			continue
		}
		acct, err := types.FullAccount(newBlob)
		if err != nil {
			// Treat an undecodable account as an invalidation rather than risk
			// caching a corrupt value.
			change.Deleted = true
			out.Accounts[addr] = change
			continue
		}
		change.NewAccount = acct

		if prev != nil {
			change.BalanceChanged = prev.Balance == nil || acct.Balance == nil || prev.Balance.Cmp(acct.Balance) != 0
			change.NonceChanged = prev.Nonce != acct.Nonce
			change.CodeChanged = common.BytesToHash(prev.CodeHash) != common.BytesToHash(acct.CodeHash)
		} else {
			change.BalanceChanged = true
			change.NonceChanged = true
			change.CodeChanged = common.BytesToHash(acct.CodeHash) != types.EmptyCodeHash
		}
		out.Accounts[addr] = change
	}

	// Contract code mutations.
	for addr, code := range sc.codes {
		cc := &CodeChange{
			Address:  addr,
			CodeHash: code.hash,
			Blob:     code.blob,
		}
		if change, ok := out.Accounts[addr]; ok {
			cc.Created = change.Created
			cc.Deleted = change.Deleted
		}
		out.Codes[addr] = cc
	}

	// Storage slot mutations. The storages map is always keyed by slot-key hash.
	for addrHash, slots := range sc.storages {
		addr, ok := hashToAddr[addrHash]
		if !ok {
			// Storage changed for an account not present in accountsOrigin. This
			// is unexpected, but skipping is safe: the slot cache simply misses
			// and falls through to the backing reader.
			continue
		}
		for slotHash, blob := range slots {
			change := SlotChange{Contract: addr, SlotHash: slotHash}
			if len(blob) == 0 {
				change.Deleted = true
			} else {
				change.NewValue = decodeSlotValue(blob)
			}
			out.Slots = append(out.Slots, change)
		}
	}
	return out
}

// decodeSlotValue decodes a prefix-zero-trimmed RLP storage value into a hash.
func decodeSlotValue(blob []byte) common.Hash {
	_, content, _, err := rlp.Split(blob)
	if err != nil {
		return common.Hash{}
	}
	var value common.Hash
	value.SetBytes(content)
	return value
}

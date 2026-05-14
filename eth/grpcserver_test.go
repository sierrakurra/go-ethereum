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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/stateservice"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestBlockRefToNumberOrHash(t *testing.T) {
	hash := common.HexToHash("0xabcdef0000000000000000000000000000000000000000000000000000000000")

	tests := []struct {
		name    string
		ref     *stateservice.BlockRef
		wantErr bool
		check   func(t *testing.T, got rpc.BlockNumberOrHash)
	}{
		{
			name: "nil defaults to latest",
			ref:  nil,
			check: func(t *testing.T, got rpc.BlockNumberOrHash) {
				if n, ok := got.Number(); !ok || n != rpc.LatestBlockNumber {
					t.Fatalf("expected latest, got %+v", got)
				}
			},
		},
		{
			name: "explicit latest",
			ref:  &stateservice.BlockRef{Latest: true, Number: 5},
			check: func(t *testing.T, got rpc.BlockNumberOrHash) {
				if n, ok := got.Number(); !ok || n != rpc.LatestBlockNumber {
					t.Fatalf("explicit latest must win, got %+v", got)
				}
			},
		},
		{
			name: "negative number is latest",
			ref:  &stateservice.BlockRef{Number: -1},
			check: func(t *testing.T, got rpc.BlockNumberOrHash) {
				if n, ok := got.Number(); !ok || n != rpc.LatestBlockNumber {
					t.Fatalf("negative number must map to latest, got %+v", got)
				}
			},
		},
		{
			name: "positive number",
			ref:  &stateservice.BlockRef{Number: 42},
			check: func(t *testing.T, got rpc.BlockNumberOrHash) {
				if n, ok := got.Number(); !ok || n != rpc.BlockNumber(42) {
					t.Fatalf("expected block 42, got %+v", got)
				}
			},
		},
		{
			name: "hash",
			ref:  &stateservice.BlockRef{Hash: hash.Bytes()},
			check: func(t *testing.T, got rpc.BlockNumberOrHash) {
				if h, ok := got.Hash(); !ok || h != hash {
					t.Fatalf("expected hash %s, got %+v", hash.Hex(), got)
				}
			},
		},
		{
			name:    "malformed hash",
			ref:     &stateservice.BlockRef{Hash: []byte{0x01, 0x02}},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := blockRefToNumberOrHash(tc.ref)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tc.check(t, got)
		})
	}
}

func TestValidAddress(t *testing.T) {
	if _, err := validAddress(make([]byte, common.AddressLength)); err != nil {
		t.Fatalf("20-byte address must be valid: %v", err)
	}
	if _, err := validAddress([]byte{0x01}); err == nil {
		t.Fatalf("short address must be rejected")
	}
}

// Copyright 2026 The go-ethereum Authors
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

	"github.com/ethereum/go-ethereum/core/types"
)

func TestReaderWithCacheReuse(t *testing.T) {
	db := NewDatabaseForTesting()

	first, err := db.ReaderWithCache(types.EmptyRootHash)
	if err != nil {
		t.Fatalf("failed to create first shared reader: %v", err)
	}
	second, err := db.ReaderWithCache(types.EmptyRootHash)
	if err != nil {
		t.Fatalf("failed to create second shared reader: %v", err)
	}
	if first != second {
		t.Fatalf("expected shared reader cache to reuse reader instance for the same root")
	}
}

package eth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

type statePreloadConfig struct {
	Version int                 `json:"version"`
	Entries []statePreloadEntry `json:"entries"`
}

type statePreloadEntry struct {
	Address  string   `json:"address"`
	WarmCode *bool    `json:"warm_code,omitempty"`
	Slots    []string `json:"slots,omitempty"`
}

type preloadStats struct {
	Entries     int `json:"entries"`
	Accounts    int `json:"accounts"`
	Codes       int `json:"codes"`
	Slots       int `json:"slots"`
	InvalidAddr int `json:"invalid_addr"`
	InvalidSlot int `json:"invalid_slot"`
	ReadErrors  int `json:"read_errors"`
}

func (s *Ethereum) preloadStateCacheFromFile(path string, root common.Hash) (preloadStats, error) {
	var stats preloadStats
	raw, err := os.ReadFile(path)

	if err != nil {
		return stats, fmt.Errorf("read preload file: %w", err)
	}

	var cfg statePreloadConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return stats, fmt.Errorf("decode preload json: %w", err)
	}

	reader, err := s.blockchain.StateReaderAtWithSharedCache(root)
	if err != nil {
		return stats, fmt.Errorf("create shared reader: %w", err)
	}

	stats.Entries = len(cfg.Entries)

	for _, e := range cfg.Entries {
		if !common.IsHexAddress(e.Address) {
			stats.InvalidAddr++
			continue
		}

		addr := common.HexToAddress(e.Address)
		acct, err := reader.Account(addr)

		if err != nil {
			stats.ReadErrors++
			continue
		}
		stats.Accounts++

		warmCode := true
		if e.WarmCode != nil {
			warmCode = *e.WarmCode
		}

		if warmCode && acct != nil && len(acct.CodeHash) > 0 && !bytes.Equal(acct.CodeHash, types.EmptyCodeHash[:]) {
			if _, err := reader.Code(addr, common.BytesToHash(acct.CodeHash)); err != nil {
				stats.ReadErrors++
			} else {
				stats.Codes++
			}
		}

		for _, sh := range e.Slots {
			var slot common.Hash
			if err := slot.UnmarshalText([]byte(sh)); err != nil {
				stats.InvalidSlot++
				continue
			}

			_, err := reader.Storage(addr, slot)
			if err != nil {
				stats.ReadErrors++
			} else {
				stats.Slots++
			}
		}
	}

	log.Info("State preload completed",
		"root", root,
		"entries", stats.Entries,
		"accounts", stats.Accounts,
		"codes", stats.Codes,
		"slots", stats.Slots,
		"invalid_addr", stats.InvalidAddr,
		"invalid_slot", stats.InvalidSlot,
		"read_errors", stats.ReadErrors,
	)
	return stats, nil
}

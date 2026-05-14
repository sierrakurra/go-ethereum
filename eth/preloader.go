package eth

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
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

func loadStatePreloadEntriesFromFile(path string) ([]state.PrefetchEntry, preloadStats, error) {
	var stats preloadStats
	raw, err := os.ReadFile(path)

	if err != nil {
		return nil, stats, fmt.Errorf("read preload file: %w", err)
	}

	var cfg statePreloadConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, stats, fmt.Errorf("decode preload json: %w", err)
	}

	stats.Entries = len(cfg.Entries)
	entries := make([]state.PrefetchEntry, 0, len(cfg.Entries))

	for _, e := range cfg.Entries {
		if !common.IsHexAddress(e.Address) {
			stats.InvalidAddr++
			continue
		}

		addr := common.HexToAddress(e.Address)
		warmCode := true
		if e.WarmCode != nil {
			warmCode = *e.WarmCode
		}

		entry := state.PrefetchEntry{Address: addr, WarmCode: warmCode}
		for _, sh := range e.Slots {
			var slot common.Hash
			if err := slot.UnmarshalText([]byte(sh)); err != nil {
				stats.InvalidSlot++
				continue
			}
			entry.Slots = append(entry.Slots, slot)
		}
		entries = append(entries, entry)
	}
	return entries, stats, nil
}

func (s *Ethereum) preloadStateCache(root common.Hash, entries []state.PrefetchEntry, stats preloadStats) (preloadStats, error) {
	if stats.Entries == 0 {
		stats.Entries = len(entries)
	}
	prefetchStats, err := s.blockchain.PrefetchStateEntries(root, entries)
	if err != nil {
		return stats, fmt.Errorf("prefetch state entries: %w", err)
	}
	stats.Accounts = prefetchStats.Accounts
	stats.Codes = prefetchStats.Codes
	stats.Slots = prefetchStats.Slots
	stats.ReadErrors = prefetchStats.ReadErrors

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

func (s *Ethereum) preloadStateCacheFromFile(path string, root common.Hash) (preloadStats, error) {
	entries, stats, err := loadStatePreloadEntriesFromFile(path)
	if err != nil {
		return stats, err
	}
	return s.preloadStateCache(root, entries, stats)
}

// startAdaptiveTTL creates the adaptive TTL controller over the cross-block
// cache and seeds it with the configured prefetch targets. It is a no-op when
// the cache is disabled, the controller is disabled, or no targets are tracked.
func (s *Ethereum) startAdaptiveTTL() {
	if !s.config.AdaptiveTTLEnable {
		return
	}
	cache := s.blockchain.CrossBlockCache()
	if cache == nil || cache.Metrics() == nil {
		return
	}
	cfg := s.prefetchStore.Config()
	mgr := state.NewAdaptiveTTLManager(cache, cfg.AdaptiveConfig())

	accounts, slots := cfg.adaptiveTargets()
	for addr, ttl := range accounts {
		mgr.TrackAccount(addr, ttl)
	}
	for key, ttl := range slots {
		mgr.TrackSlot(key, ttl)
	}
	mgr.Start()
	s.adaptiveTTL = mgr
	log.Info("Started adaptive TTL controller",
		"accounts", len(accounts), "slots", len(slots))
}

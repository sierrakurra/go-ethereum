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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/crypto"
)

// jsonDuration is a time.Duration that marshals to / unmarshals from either a Go
// duration string (e.g. "5m") or a plain nanosecond number, so the prefetch
// config file can use human-readable durations.
type jsonDuration time.Duration

func (d jsonDuration) Duration() time.Duration { return time.Duration(d) }

func (d jsonDuration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *jsonDuration) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	// Numeric form: interpret as nanoseconds.
	if b[0] != '"' {
		var n int64
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*d = jsonDuration(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = jsonDuration(parsed)
	return nil
}

// PrefetchSlot describes a single tracked storage slot together with its TTL
// bounds used to seed the adaptive controller.
type PrefetchSlot struct {
	Address string       `json:"address"`
	TTL     jsonDuration `json:"ttl,omitempty"`
	MinTTL  jsonDuration `json:"minTtl,omitempty"`
	MaxTTL  jsonDuration `json:"maxTtl,omitempty"`
}

// UnmarshalJSON accepts both a bare hex string ("0x..") and a full object form,
// preserving backward compatibility with the simple preload format.
func (s *PrefetchSlot) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var addr string
		if err := json.Unmarshal(b, &addr); err != nil {
			return err
		}
		s.Address = addr
		return nil
	}
	type alias PrefetchSlot
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*s = PrefetchSlot(a)
	return nil
}

// PrefetchConfigEntry is a tracked account and the slots to warm for it.
type PrefetchConfigEntry struct {
	Address  string         `json:"address"`
	WarmCode *bool          `json:"warm_code,omitempty"`
	Slots    []PrefetchSlot `json:"slots,omitempty"`
}

// PrefetchConfig is the on-disk configuration governing both the proactive
// prefetch targets and the adaptive TTL controller. It is the structured,
// versioned successor to the simple preload file.
type PrefetchConfig struct {
	Version int `json:"version"`

	// Adaptive controller parameters (all optional; sensible defaults apply).
	AnalysisWindow jsonDuration `json:"analysisWindow,omitempty"`
	TargetHitRate  float64      `json:"targetHitRate,omitempty"`
	IncreaseFactor float64      `json:"increaseFactor,omitempty"`
	DecreaseFactor float64      `json:"decreaseFactor,omitempty"`

	// Baseline cache retention (optional).
	AccountTTL jsonDuration `json:"accountTtl,omitempty"`
	CodeTTL    jsonDuration `json:"codeTtl,omitempty"`
	SlotTTL    jsonDuration `json:"slotTtl,omitempty"`
	MinTTL     jsonDuration `json:"minTtl,omitempty"`
	MaxTTL     jsonDuration `json:"maxTtl,omitempty"`

	// Cache sizing (optional).
	AccountCapacity int `json:"accountCapacity,omitempty"`
	CodeCapacity    int `json:"codeCapacity,omitempty"`
	SlotCapacity    int `json:"slotCapacity,omitempty"`

	Entries []PrefetchConfigEntry `json:"entries"`
}

// DefaultPrefetchConfig returns an empty, valid configuration.
func DefaultPrefetchConfig() *PrefetchConfig {
	return &PrefetchConfig{Version: 1}
}

// Validate checks the configuration for structural errors. It does not mutate
// the receiver.
func (c *PrefetchConfig) Validate() error {
	if c.Version <= 0 {
		return errors.New("prefetch config: version must be positive")
	}
	if c.TargetHitRate < 0 || c.TargetHitRate > 1 {
		return fmt.Errorf("prefetch config: targetHitRate %.3f out of range [0,1]", c.TargetHitRate)
	}
	if c.IncreaseFactor != 0 && c.IncreaseFactor < 1 {
		return fmt.Errorf("prefetch config: increaseFactor %.3f must be >= 1", c.IncreaseFactor)
	}
	if c.DecreaseFactor != 0 && (c.DecreaseFactor <= 0 || c.DecreaseFactor > 1) {
		return fmt.Errorf("prefetch config: decreaseFactor %.3f must be in (0,1]", c.DecreaseFactor)
	}
	if c.MinTTL != 0 && c.MaxTTL != 0 && c.MinTTL > c.MaxTTL {
		return fmt.Errorf("prefetch config: minTtl %s exceeds maxTtl %s", c.MinTTL.Duration(), c.MaxTTL.Duration())
	}
	for i, e := range c.Entries {
		if !common.IsHexAddress(e.Address) {
			return fmt.Errorf("prefetch config: entry %d has invalid address %q", i, e.Address)
		}
		for j, s := range e.Slots {
			var slot common.Hash
			if err := slot.UnmarshalText([]byte(s.Address)); err != nil {
				return fmt.Errorf("prefetch config: entry %d slot %d invalid key %q", i, j, s.Address)
			}
		}
	}
	return nil
}

// StateCacheConfig derives the cross-block cache configuration from the prefetch
// config, falling back to package defaults for unset fields.
func (c *PrefetchConfig) StateCacheConfig() state.StateCacheConfig {
	return state.StateCacheConfig{
		AccountCapacity: c.AccountCapacity,
		CodeCapacity:    c.CodeCapacity,
		SlotCapacity:    c.SlotCapacity,
		AccountTTL:      c.AccountTTL.Duration(),
		CodeTTL:         c.CodeTTL.Duration(),
		SlotTTL:         c.SlotTTL.Duration(),
	}
}

// AdaptiveConfig derives the adaptive controller configuration.
func (c *PrefetchConfig) AdaptiveConfig() state.AdaptiveTTLConfig {
	return state.AdaptiveTTLConfig{
		AnalysisWindow: c.AnalysisWindow.Duration(),
		TargetHitRate:  c.TargetHitRate,
		IncreaseFactor: c.IncreaseFactor,
		DecreaseFactor: c.DecreaseFactor,
		MinTTL:         c.MinTTL.Duration(),
		MaxTTL:         c.MaxTTL.Duration(),
	}
}

// PrefetchEntries converts the config into the runtime prefetch entry list
// consumed by the blockchain. Invalid addresses/slots are skipped (they are
// reported by Validate, which the caller is expected to run first).
func (c *PrefetchConfig) PrefetchEntries() []state.PrefetchEntry {
	entries := make([]state.PrefetchEntry, 0, len(c.Entries))
	for _, e := range c.Entries {
		if !common.IsHexAddress(e.Address) {
			continue
		}
		warm := true
		if e.WarmCode != nil {
			warm = *e.WarmCode
		}
		entry := state.PrefetchEntry{Address: common.HexToAddress(e.Address), WarmCode: warm}
		for _, s := range e.Slots {
			var slot common.Hash
			if err := slot.UnmarshalText([]byte(s.Address)); err != nil {
				continue
			}
			entry.Slots = append(entry.Slots, slot)
		}
		entries = append(entries, entry)
	}
	return entries
}

// adaptiveTargets returns, for each valid (account, slot) pair, the storage slot
// key and the base TTL the adaptive manager should seed it with.
func (c *PrefetchConfig) adaptiveTargets() (accounts map[common.Address]time.Duration, slots map[state.StorageSlotKey]time.Duration) {
	accounts = make(map[common.Address]time.Duration)
	slots = make(map[state.StorageSlotKey]time.Duration)
	for _, e := range c.Entries {
		if !common.IsHexAddress(e.Address) {
			continue
		}
		addr := common.HexToAddress(e.Address)
		accounts[addr] = c.AccountTTL.Duration()
		for _, s := range e.Slots {
			var raw common.Hash
			if err := raw.UnmarshalText([]byte(s.Address)); err != nil {
				continue
			}
			key := state.StorageSlotKey{Contract: addr, SlotHash: crypto.Keccak256Hash(raw.Bytes())}
			slots[key] = s.TTL.Duration()
		}
	}
	return accounts, slots
}

// PrefetchConfigStore provides safe, atomic, versioned persistence of a
// PrefetchConfig on disk. All exported methods are safe for concurrent use.
type PrefetchConfigStore struct {
	path string

	mu  sync.RWMutex
	cfg *PrefetchConfig
}

// NewPrefetchConfigStore constructs a store backed by the file at path. The file
// need not exist yet.
func NewPrefetchConfigStore(path string) *PrefetchConfigStore {
	return &PrefetchConfigStore{path: path, cfg: DefaultPrefetchConfig()}
}

// Path returns the backing file path.
func (s *PrefetchConfigStore) Path() string { return s.path }

// Load reads and validates the configuration from disk, caching it in memory. A
// missing file yields the default (empty) configuration without error.
func (s *PrefetchConfigStore) Load() (*PrefetchConfig, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		cfg := DefaultPrefetchConfig()
		s.mu.Lock()
		s.cfg = cfg
		s.mu.Unlock()
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read prefetch config: %w", err)
	}
	var cfg PrefetchConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode prefetch config: %w", err)
	}
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cfg = &cfg
	s.mu.Unlock()
	return &cfg, nil
}

// Config returns the in-memory configuration most recently loaded or saved.
func (s *PrefetchConfigStore) Config() *PrefetchConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// AddEntry inserts or replaces the prefetch entry for addr and persists the
// updated configuration. Passing the same address again overwrites the previous
// entry, so it doubles as an update. The stored, validated config is returned.
func (s *PrefetchConfigStore) AddEntry(entry PrefetchConfigEntry) (*PrefetchConfig, error) {
	if !common.IsHexAddress(entry.Address) {
		return nil, fmt.Errorf("prefetch config: invalid address %q", entry.Address)
	}
	canonical := common.HexToAddress(entry.Address).Hex()
	entry.Address = canonical

	cfg := s.Config().clone()
	replaced := false
	for i := range cfg.Entries {
		if common.HexToAddress(cfg.Entries[i].Address) == common.HexToAddress(canonical) {
			cfg.Entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		cfg.Entries = append(cfg.Entries, entry)
	}
	if err := s.Save(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// RemoveEntry deletes the prefetch entry for addr and persists the change. The
// boolean reports whether an entry was actually removed.
func (s *PrefetchConfigStore) RemoveEntry(addr common.Address) (*PrefetchConfig, bool, error) {
	cfg := s.Config().clone()
	filtered := cfg.Entries[:0]
	removed := false
	for _, e := range cfg.Entries {
		if common.IsHexAddress(e.Address) && common.HexToAddress(e.Address) == addr {
			removed = true
			continue
		}
		filtered = append(filtered, e)
	}
	cfg.Entries = filtered
	if !removed {
		return cfg, false, nil
	}
	if err := s.Save(cfg); err != nil {
		return nil, false, err
	}
	return cfg, true, nil
}

// clone returns a deep-enough copy of the config so that callers can mutate the
// entry slice without disturbing the store's currently published config.
func (c *PrefetchConfig) clone() *PrefetchConfig {
	cp := *c
	cp.Entries = make([]PrefetchConfigEntry, len(c.Entries))
	copy(cp.Entries, c.Entries)
	return &cp
}

// Save validates cfg, bumps its version, and writes it atomically: the previous
// file (if any) is backed up to "<path>.bak", the new content is written to a
// temporary file in the same directory, fsynced, and renamed over the target so
// a crash can never leave a partially-written config.
func (s *PrefetchConfigStore) Save(cfg *PrefetchConfig) error {
	if cfg == nil {
		return errors.New("prefetch config: nil config")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg.Version = s.cfg.Version + 1

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode prefetch config: %w", err)
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	// Best-effort backup of the existing file.
	if existing, err := os.ReadFile(s.path); err == nil {
		_ = os.WriteFile(s.path+".bak", existing, 0o644)
	}

	tmp, err := os.CreateTemp(dir, ".prefetch-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op if the rename succeeded

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("commit config: %w", err)
	}
	s.cfg = cfg
	return nil
}

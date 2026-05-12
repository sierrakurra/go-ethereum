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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func TestPrefetchConfigSlotFormsParse(t *testing.T) {
	const data = `{
      "version": 2,
      "analysisWindow": "45s",
      "targetHitRate": 0.95,
      "increaseFactor": 1.5,
      "decreaseFactor": 0.5,
      "slotTtl": "5m",
      "entries": [
        {
          "address": "0x000000000000000000000000000000000000dEaD",
          "warm_code": true,
          "slots": [
            "0x0000000000000000000000000000000000000000000000000000000000000001",
            {"address": "0x0000000000000000000000000000000000000000000000000000000000000002", "ttl": "10m", "minTtl": "1m", "maxTtl": "1h"}
          ]
        }
      ]
    }`
	dir := t.TempDir()
	path := filepath.Join(dir, "prefetch.json")
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	store := NewPrefetchConfigStore(path)
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Version != 2 {
		t.Fatalf("version = %d, want 2", cfg.Version)
	}
	if cfg.AnalysisWindow.Duration() != 45*time.Second {
		t.Fatalf("analysisWindow = %s, want 45s", cfg.AnalysisWindow.Duration())
	}
	entries := cfg.PrefetchEntries()
	if len(entries) != 1 || len(entries[0].Slots) != 2 {
		t.Fatalf("expected 1 entry with 2 slots, got %+v", entries)
	}
	_, slots := cfg.adaptiveTargets()
	if len(slots) != 2 {
		t.Fatalf("expected 2 adaptive slot targets, got %d", len(slots))
	}
}

func TestPrefetchConfigStoreAtomicSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prefetch.json")
	store := NewPrefetchConfigStore(path)

	cfg := DefaultPrefetchConfig()
	warm := true
	cfg.Entries = []PrefetchConfigEntry{
		{Address: "0x000000000000000000000000000000000000dEaD", WarmCode: &warm},
	}
	if err := store.Save(cfg); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Version is bumped on save (default in-memory was 1 -> 2).
	if cfg.Version != 2 {
		t.Fatalf("version after save = %d, want 2", cfg.Version)
	}
	// Reload from disk and confirm persistence.
	store2 := NewPrefetchConfigStore(path)
	reloaded, err := store2.Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Entries) != 1 {
		t.Fatalf("reloaded entries = %d, want 1", len(reloaded.Entries))
	}

	// A second save should create a backup of the previous content.
	if err := store.Save(cfg); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("expected backup file: %v", err)
	}
}

func TestPrefetchConfigValidate(t *testing.T) {
	cfg := DefaultPrefetchConfig()
	cfg.Entries = []PrefetchConfigEntry{{Address: "not-an-address"}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected validation error for bad address")
	}

	cfg = DefaultPrefetchConfig()
	cfg.TargetHitRate = 1.5
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected validation error for out-of-range hit rate")
	}
}

func TestPrefetchConfigStoreAddRemoveEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prefetch.json")
	store := NewPrefetchConfigStore(path)

	const addr = "0x000000000000000000000000000000000000dEaD"
	warm := true
	slot := "0x0000000000000000000000000000000000000000000000000000000000000001"

	cfg, err := store.AddEntry(PrefetchConfigEntry{
		Address:  addr,
		WarmCode: &warm,
		Slots:    []PrefetchSlot{{Address: slot}},
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if len(cfg.Entries) != 1 || len(cfg.Entries[0].Slots) != 1 {
		t.Fatalf("expected 1 entry with 1 slot, got %+v", cfg.Entries)
	}

	// Re-adding the same address must replace, not duplicate.
	cfg, err = store.AddEntry(PrefetchConfigEntry{Address: addr, WarmCode: &warm})
	if err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if len(cfg.Entries) != 1 {
		t.Fatalf("re-add must replace, got %d entries", len(cfg.Entries))
	}
	if len(cfg.Entries[0].Slots) != 0 {
		t.Fatalf("re-add must overwrite slots, got %d", len(cfg.Entries[0].Slots))
	}

	// Removal persists and reports the hit.
	_, removed, err := store.RemoveEntry(common.HexToAddress(addr))
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !removed {
		t.Fatalf("expected removal to report a hit")
	}

	reloaded, err := NewPrefetchConfigStore(path).Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Entries) != 0 {
		t.Fatalf("expected empty entries after removal, got %d", len(reloaded.Entries))
	}

	// Removing a missing entry is a no-op, not an error.
	if _, removed, err := store.RemoveEntry(common.HexToAddress("0x01")); err != nil || removed {
		t.Fatalf("removing absent entry: removed=%v err=%v", removed, err)
	}
}

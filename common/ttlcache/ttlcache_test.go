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

package ttlcache

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a manually advanced time source for deterministic TTL tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_700_000_000, 0)}
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func TestSetGet(t *testing.T) {
	c := New[string, int](0, 0)
	c.Set("a", 1)
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("expected (1,true), got (%d,%v)", v, ok)
	}
	if _, ok := c.Get("missing"); ok {
		t.Fatalf("expected miss for absent key")
	}
}

func TestTTLExpiry(t *testing.T) {
	clock := newFakeClock()
	c := New[string, int](0, 100*time.Millisecond).withClock(clock.Now)

	c.Set("a", 1)
	if _, ok := c.Get("a"); !ok {
		t.Fatalf("entry should be live immediately after Set")
	}
	clock.advance(50 * time.Millisecond)
	if _, ok := c.Get("a"); !ok {
		t.Fatalf("entry should still be live before TTL elapses")
	}
	clock.advance(60 * time.Millisecond)
	if _, ok := c.Get("a"); ok {
		t.Fatalf("entry should be expired after TTL elapses")
	}
	if c.Len() != 0 {
		t.Fatalf("expired entry should be reclaimed on access, len=%d", c.Len())
	}
	if s := c.Stats(); s.Expirations != 1 {
		t.Fatalf("expected 1 expiration, got %d", s.Expirations)
	}
}

func TestPerEntryTTL(t *testing.T) {
	clock := newFakeClock()
	c := New[string, int](0, time.Hour).withClock(clock.Now)

	c.SetWithTTL("short", 1, 10*time.Millisecond)
	c.SetWithTTL("long", 2, time.Hour)

	clock.advance(20 * time.Millisecond)
	if _, ok := c.Get("short"); ok {
		t.Fatalf("short entry should have expired")
	}
	if v, ok := c.Get("long"); !ok || v != 2 {
		t.Fatalf("long entry should still be live")
	}
}

func TestLRUEviction(t *testing.T) {
	c := New[int, int](3, 0)
	for i := 0; i < 3; i++ {
		c.Set(i, i)
	}
	// Touch key 0 so it becomes most-recently-used; key 1 is now the LRU.
	if _, ok := c.Get(0); !ok {
		t.Fatalf("key 0 should be present")
	}
	c.Set(3, 3) // triggers eviction of the LRU entry (key 1)

	if _, ok := c.Get(1); ok {
		t.Fatalf("key 1 should have been evicted as least-recently-used")
	}
	for _, k := range []int{0, 2, 3} {
		if _, ok := c.Get(k); !ok {
			t.Fatalf("key %d should still be cached", k)
		}
	}
	if s := c.Stats(); s.Evictions != 1 {
		t.Fatalf("expected 1 eviction, got %d", s.Evictions)
	}
}

func TestSetTTLRetune(t *testing.T) {
	clock := newFakeClock()
	c := New[string, int](0, 10*time.Millisecond).withClock(clock.Now)

	c.Set("a", 1)
	if ok := c.SetTTL("a", time.Hour); !ok {
		t.Fatalf("SetTTL should succeed for a live entry")
	}
	clock.advance(time.Minute)
	if _, ok := c.Get("a"); !ok {
		t.Fatalf("entry should survive after TTL extension")
	}
	if ok := c.SetTTL("missing", time.Hour); ok {
		t.Fatalf("SetTTL should fail for absent entry")
	}
}

func TestDeleteAndDeleteWhere(t *testing.T) {
	c := New[string, int](0, 0)
	c.Set("keep", 1)
	c.Set("drop:1", 2)
	c.Set("drop:2", 3)

	if !c.Delete("keep") {
		t.Fatalf("Delete should report removal of existing key")
	}
	if c.Delete("keep") {
		t.Fatalf("Delete should report false for absent key")
	}
	removed := c.DeleteWhere(func(k string) bool { return len(k) >= 4 && k[:4] == "drop" })
	if removed != 2 {
		t.Fatalf("expected DeleteWhere to remove 2 entries, got %d", removed)
	}
	if c.Len() != 0 {
		t.Fatalf("cache should be empty, len=%d", c.Len())
	}
}

func TestJanitorReclaims(t *testing.T) {
	c := New[int, int](0, 20*time.Millisecond)
	for i := 0; i < 10; i++ {
		c.Set(i, i)
	}
	c.StartJanitor(5 * time.Millisecond)
	defer c.Stop()

	deadline := time.Now().Add(2 * time.Second)
	for c.Len() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("janitor failed to reclaim entries, len=%d", c.Len())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestConcurrentAccess(t *testing.T) {
	c := New[int, int](256, time.Minute)
	var wg sync.WaitGroup
	var errCount atomic.Int64
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				k := (base*2000 + i) % 512
				c.Set(k, k)
				if v, ok := c.Get(k); ok && v != k {
					errCount.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("observed %d inconsistent reads under concurrency", errCount.Load())
	}
}

func TestPeekDoesNotAffectRecency(t *testing.T) {
	c := New[int, int](2, 0)
	c.Set(1, 1)
	c.Set(2, 2)
	// Peek key 1 (should NOT make it most-recently-used).
	if _, ok := c.Peek(1); !ok {
		t.Fatalf("peek should find key 1")
	}
	c.Set(3, 3) // evicts the LRU, which is still key 1 despite the peek
	if _, ok := c.Peek(1); ok {
		t.Fatalf("key 1 should have been evicted; Peek must not refresh recency")
	}
}

func ExampleCache() {
	c := New[string, int](128, time.Minute)
	c.Set("answer", 42)
	v, ok := c.Get("answer")
	fmt.Println(v, ok)
	// Output: 42 true
}

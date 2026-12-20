package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestCacheRoundTrip(t *testing.T) {
	c, err := NewCache[string, string](100, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set("key1", "val1")
	val, found := c.Get("key1")
	if !found {
		t.Fatal("key1 not found")
	}
	if val != "val1" {
		t.Fatalf("expected 'val1', got %q", val)
	}
}

func TestCacheGetNonExistent(t *testing.T) {
	c, err := NewCache[string, string](100, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	_, found := c.Get("nonexistent")
	if found {
		t.Fatal("found should be false for non-existent key")
	}
}

func TestCacheDelete(t *testing.T) {
	c, err := NewCache[string, string](100, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set("key1", "val1")
	c.Delete("key1")

	_, found := c.Get("key1")
	if found {
		t.Fatal("key1 should not be found after delete")
	}
}

func TestCacheClear(t *testing.T) {
	c, err := NewCache[string, string](100, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set("key1", "val1")
	c.Set("key2", "val2")
	c.Clear()

	_, found1 := c.Get("key1")
	_, found2 := c.Get("key2")
	if found1 || found2 {
		t.Fatal("keys should not be found after clear")
	}
}

func TestCacheOverwrite(t *testing.T) {
	c, err := NewCache[string, string](100, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set("key1", "first")
	c.Set("key1", "second")

	val, found := c.Get("key1")
	if !found || val != "second" {
		t.Fatalf("expected 'second', got %q (found=%v)", val, found)
	}
}

func TestCacheIntKey(t *testing.T) {
	c, err := NewCache[int, string](100, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set(42, "answer")
	val, found := c.Get(42)
	if !found || val != "answer" {
		t.Fatalf("expected 'answer', got %q (found=%v)", val, found)
	}
}

func TestCacheZeroCapacity(t *testing.T) {
	_, err := NewCache[string, string](0, 10*time.Second)
	if err == nil {
		t.Fatal("expected error for zero capacity")
	}
	if _, err := NewCache[string, string](10, 0); err == nil {
		t.Fatal("expected error for zero ttl")
	}
}

func TestCacheTTLExpiration(t *testing.T) {
	c, err := NewCache[string, string](10, 25*time.Millisecond)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set("k1", "v1")
	if v, ok := c.Get("k1"); !ok || v != "v1" {
		t.Fatalf("expected immediate hit, got (%q, %v)", v, ok)
	}

	time.Sleep(40 * time.Millisecond)
	if _, ok := c.Get("k1"); ok {
		t.Fatal("expected k1 to expire after ttl")
	}
}

func TestCacheLRUEviction(t *testing.T) {
	c, err := NewCache[string, int](2, 10*time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	c.Set("a", 1)
	c.Set("b", 2)
	// Touch "a" so "b" becomes least recently used.
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = (%d, %v)", v, ok)
	}
	c.Set("c", 3)

	if _, ok := c.Get("b"); ok {
		t.Fatal("expected least recently used key 'b' to be evicted")
	}
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("expected 'a' to remain, got (%d, %v)", v, ok)
	}
	if v, ok := c.Get("c"); !ok || v != 3 {
		t.Fatalf("expected 'c' to remain, got (%d, %v)", v, ok)
	}
}

func TestCacheConcurrentAccess(t *testing.T) {
	c, err := NewCache[string, int](32, time.Second)
	if err != nil {
		t.Fatalf("NewCache() error = %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				key := fmt.Sprintf("k-%d", (id*10+i)%40)
				c.Set(key, i)
				_, _ = c.Get(key)
				if i%10 == 0 {
					c.Delete(key)
				}
			}
		}(g)
	}
	wg.Wait()
}

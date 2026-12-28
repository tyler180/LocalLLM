package dedup

import (
	"sync"
	"testing"
	"time"
)

func TestSeenMark(t *testing.T) {
	c := New(time.Minute, 100, nil)
	if c.Seen("e1") {
		t.Error("unseen id reported as seen")
	}
	c.Mark("e1")
	if !c.Seen("e1") {
		t.Error("marked id not reported as seen")
	}
}

func TestTTLExpiry(t *testing.T) {
	now := time.Now()
	c := New(time.Minute, 100, func() time.Time { return now })
	c.Mark("e1")
	if !c.Seen("e1") {
		t.Fatal("should be seen immediately")
	}
	now = now.Add(2 * time.Minute)
	if c.Seen("e1") {
		t.Error("expired id must not be seen")
	}
	// Re-marking after expiry works.
	now = now.Add(-2 * time.Minute)
	c.Mark("e1")
	if !c.Seen("e1") {
		t.Error("re-marked id must be seen")
	}
}

func TestLRUEviction(t *testing.T) {
	c := New(time.Hour, 3, nil)
	for _, id := range []string{"a", "b", "c", "d"} {
		c.Mark(id)
	}
	if c.Len() != 3 {
		t.Errorf("Len = %d, want 3", c.Len())
	}
	if c.Seen("a") {
		t.Error("oldest entry should have been evicted")
	}
	for _, id := range []string{"b", "c", "d"} {
		if !c.Seen(id) {
			t.Errorf("%s should still be present", id)
		}
	}
}

func TestMarkIdempotent(t *testing.T) {
	c := New(time.Hour, 2, nil)
	c.Mark("a")
	c.Mark("b")
	c.Mark("a") // move to front; "b" becomes oldest
	c.Mark("c") // evicts "b"
	if c.Seen("b") {
		t.Error("b should have been evicted")
	}
	if !c.Seen("a") || !c.Seen("c") {
		t.Error("a and c should be present")
	}
}

func TestEmptyIDIgnored(t *testing.T) {
	c := New(time.Hour, 10, nil)
	c.Mark("")
	if c.Seen("") {
		t.Error("empty id must never be seen")
	}
}

func TestStats(t *testing.T) {
	c := New(time.Hour, 10, nil)
	c.Mark("a")
	c.Seen("a")
	c.Seen("b")
	hits, misses := c.Stats()
	if hits != 1 || misses != 1 {
		t.Errorf("hits=%d misses=%d", hits, misses)
	}
}

// TestConcurrentSeenMark exercises the cache under concurrent access with the
// race detector enabled.
func TestConcurrentSeenMark(t *testing.T) {
	c := New(time.Hour, 50, nil)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := string(rune('a' + i%10))
			for j := 0; j < 100; j++ {
				c.Seen(id)
				c.Mark(id)
				c.Len()
				c.Stats()
			}
		}(i)
	}
	wg.Wait()
}

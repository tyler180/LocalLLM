package dedup

import (
	"sync"
	"testing"
	"time"
)

func TestResolveFirstThenComplete(t *testing.T) {
	s := NewStore(time.Minute)
	first, completed, _ := s.Resolve("evt-1")
	if !first || completed {
		t.Fatalf("first=%v completed=%v", first, completed)
	}
	s.Complete("evt-1")

	first, completed, _ = s.Resolve("evt-1")
	if first || !completed {
		t.Fatalf("after complete: first=%v completed=%v", first, completed)
	}
}

func TestConcurrentDuplicateDeliveryCollapsesToOneOwner(t *testing.T) {
	s := NewStore(time.Minute)
	const deliveries = 50

	var wg sync.WaitGroup
	var mu sync.Mutex
	owners := 0
	completed := 0

	start := make(chan struct{})
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			first, done, ch := s.Resolve("evt-dup")
			switch {
			case first:
				mu.Lock()
				owners++
				mu.Unlock()
				time.Sleep(5 * time.Millisecond) // simulate work
				s.Complete("evt-dup")
			case done:
				<-ch
				mu.Lock()
				completed++
				mu.Unlock()
			default:
				<-ch
				mu.Lock()
				completed++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if owners != 1 {
		t.Errorf("owners = %d, want exactly 1", owners)
	}
	if completed != deliveries-1 {
		t.Errorf("completed duplicates = %d, want %d", completed, deliveries-1)
	}
}

func TestReleaseAllowsRetry(t *testing.T) {
	s := NewStore(time.Minute)
	first, _, _ := s.Resolve("evt-x")
	if !first {
		t.Fatal("expected first")
	}
	s.Release("evt-x")
	first2, completed2, _ := s.Resolve("evt-x")
	if !first2 || completed2 {
		t.Fatalf("after release: first=%v completed=%v", first2, completed2)
	}
}

func TestWaiterWakesOnComplete(t *testing.T) {
	s := NewStore(time.Minute)
	_, _, ch := s.Resolve("evt-w") // owner not tracked here
	go func() {
		time.Sleep(5 * time.Millisecond)
		s.Complete("evt-w")
	}()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("waiter never woke")
	}
}

func TestReclaimAfterTTL(t *testing.T) {
	now := time.Unix(0, 0)
	s := &Store{entries: map[string]*entry{}, ttl: time.Minute, now: func() time.Time { return now }}
	s.Resolve("evt-old")
	s.Complete("evt-old")

	now = now.Add(2 * time.Minute)
	s.Resolve("evt-new") // triggers reclaim
	if s.Len() != 1 {
		t.Errorf("Len = %d, want 1 (old entry reclaimed)", s.Len())
	}
}

// Package dedup provides a concurrency-safe idempotency store used to
// collapse duplicate deliveries of the same CloudTrail event (EventBridge
// at-least-once delivery, SQS redelivery, and retried batches all produce
// duplicates).
package dedup

import (
	"sync"
	"time"
)

// Status of a dedup key.
const (
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"
)

type entry struct {
	done        chan struct{}
	state       string
	completedAt time.Time
}

// Store tracks event keys. It is safe for concurrent use. Completed keys
// are reclaimed after TTL to bound memory in long-lived Lambda containers.
// In-flight keys are never reclaimed underneath their owner.
type Store struct {
	mu      sync.Mutex
	entries map[string]*entry
	ttl     time.Duration
	now     func() time.Time
}

// NewStore returns a store that reclaims completed entries after ttl.
// A ttl <= 0 disables reclamation (fine for short-lived batches).
func NewStore(ttl time.Duration) *Store {
	return &Store{
		entries: make(map[string]*entry),
		ttl:     ttl,
		now:     time.Now,
	}
}

// Resolve reports what should happen for key:
//   - first=true: the caller is the first to see this key and owns
//     completion (call Complete or Release when done).
//   - completed=true: the key already finished successfully; the delivery
//     is a duplicate and can be skipped.
//   - otherwise a previous delivery is still in flight; wait on done and
//     then treat the item as a duplicate (its owner will Complete it).
func (s *Store) Resolve(key string) (first bool, completed bool, done <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reclaimLocked()

	e, ok := s.entries[key]
	if !ok {
		e = &entry{done: make(chan struct{}), state: StatusInProgress}
		s.entries[key] = e
		return true, false, e.done
	}
	if e.state == StatusCompleted {
		return false, true, e.done
	}
	return false, false, e.done
}

// Complete marks a key finished successfully and wakes waiters.
func (s *Store) Complete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok && e.state != StatusCompleted {
		e.state = StatusCompleted
		e.completedAt = s.now()
		close(e.done)
	}
}

// Release drops an in-flight key so a later delivery can retry it. Called
// when processing fails so the key is not stuck as "in progress".
func (s *Store) Release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok && e.state != StatusCompleted {
		delete(s.entries, key)
		close(e.done)
	}
}

// Len returns the number of tracked keys (tests/diagnostics).
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *Store) reclaimLocked() {
	if s.ttl <= 0 {
		return
	}
	cutoff := s.now().Add(-s.ttl)
	for k, e := range s.entries {
		if e.state == StatusCompleted && e.completedAt.Before(cutoff) {
			delete(s.entries, k)
		}
	}
}

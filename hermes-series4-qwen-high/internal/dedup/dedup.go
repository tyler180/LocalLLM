// Package dedup provides a concurrency-safe, TTL-bounded cache used to
// suppress duplicate deliveries of the same CloudTrail event.
//
// SQS delivers at least once: the same event can arrive twice (visibility
// timeout expiry, EventBridge redelivery, DLQ redrive). The cache claims an
// event key before any side-effecting work runs; a concurrent or later
// duplicate sees the claim and is skipped. If the first attempt fails with a
// retryable error the claim is released so redelivery can process it again.
package dedup

import (
	"sort"
	"sync"
	"time"
)

// DefaultMaxEntries bounds the cache when no explicit limit is configured.
const DefaultMaxEntries = 10000

// State describes the deduplication state of an event key.
type State int

const (
	// StateNew means the key was just claimed by this caller.
	StateNew State = iota
	// StateInFlight means another worker is currently processing the key.
	StateInFlight
	// StateDone means the key was already processed successfully.
	StateDone
)

type entry struct {
	state     State
	expiresAt time.Time
}

// Token is a claim on an event key returned by Cache.Begin.
type Token struct {
	cache *Cache
	key   string
}

// Finish marks the claim as successfully processed, leaving a tombstone until
// the TTL expires so duplicates arriving later are still suppressed.
func (t Token) Finish() {
	if t.cache == nil {
		return
	}
	t.cache.mu.Lock()
	defer t.cache.mu.Unlock()
	if e, ok := t.cache.entries[t.key]; ok && e.state == StateInFlight {
		e.state = StateDone
	}
}

// Release drops the claim entirely so a redelivered message can be retried.
func (t Token) Release() {
	if t.cache == nil {
		return
	}
	t.cache.mu.Lock()
	defer t.cache.mu.Unlock()
	if e, ok := t.cache.entries[t.key]; ok && e.state == StateInFlight {
		delete(t.cache.entries, t.key)
	}
}

// Cache is a concurrency-safe set of claimed event keys with TTL-based
// expiry and a bounded size.
type Cache struct {
	mu         sync.Mutex
	entries    map[string]*entry
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
}

// New creates a cache. maxEntries <= 0 falls back to DefaultMaxEntries.
func New(ttl time.Duration, maxEntries int) *Cache {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	return &Cache{
		entries:    map[string]*entry{},
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        time.Now,
	}
}

// Begin claims key. It returns:
//
//   - (token, StateNew):      the caller owns the key and must Finish or Release.
//   - (Token{}, StateInFlight): another worker is processing the key now.
//   - (Token{}, StateDone):   the key was already processed successfully.
//
// An empty key cannot be deduplicated and always reports StateNew with a
// no-op token.
func (c *Cache) Begin(key string) (Token, State) {
	if key == "" {
		return Token{}, StateNew
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked()

	now := c.now()
	if e, ok := c.entries[key]; ok && e.expiresAt.After(now) {
		if e.state == StateDone {
			return Token{}, StateDone
		}
		return Token{}, StateInFlight
	}
	c.entries[key] = &entry{state: StateInFlight, expiresAt: now.Add(c.ttl)}
	return Token{cache: c, key: key}, StateNew
}

// Len returns the number of live entries (test/observability helper).
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// evictLocked drops expired entries and, if still over the size bound, the
// oldest completed entries first and in-flight entries last.
func (c *Cache) evictLocked() {
	now := c.now()
	for k, e := range c.entries {
		if !e.expiresAt.After(now) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) <= c.maxEntries {
		return
	}
	type kv struct {
		key string
		exp time.Time
	}
	var done, inflight []kv
	for k, e := range c.entries {
		if e.state == StateDone {
			done = append(done, kv{k, e.expiresAt})
		} else {
			inflight = append(inflight, kv{k, e.expiresAt})
		}
	}
	byExp := func(s []kv) func(i, j int) bool {
		return func(i, j int) bool { return s[i].exp.Before(s[j].exp) }
	}
	sort.Slice(done, byExp(done))
	sort.Slice(inflight, byExp(inflight))
	overflow := len(c.entries) - c.maxEntries
	for _, group := range [][]kv{done, inflight} {
		if overflow <= 0 {
			break
		}
		for i, item := range group {
			if overflow <= 0 {
				break
			}
			_ = i
			delete(c.entries, item.key)
			overflow--
		}
	}
}

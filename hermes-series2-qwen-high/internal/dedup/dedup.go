// Package dedup provides a bounded, concurrency-safe cache of recently seen
// event IDs so duplicate SQS deliveries of the same CloudTrail event do not
// cause duplicate tagging work.
package dedup

import (
	"container/list"
	"sync"
	"time"
)

// Cache is an LRU + TTL cache of event IDs.
type Cache struct {
	mu     sync.Mutex
	ttl    time.Duration
	max    int
	items  map[string]*list.Element
	order  *list.List // front = oldest
	now    func() time.Time
	hits   int
	misses int
}

type entry struct {
	id       string
	inserted time.Time
}

// New creates a cache that remembers up to max IDs for ttl duration.
// now is injectable for tests; pass nil to use time.Now.
func New(ttl time.Duration, max int, now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	return &Cache{
		ttl:   ttl,
		max:   max,
		items: make(map[string]*list.Element),
		order: list.New(),
		now:   now,
	}
}

// Seen reports whether the ID was recorded within the TTL. It does not record
// anything; call Mark after successful handling.
func (c *Cache) Seen(id string) bool {
	if id == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[id]
	if !ok {
		c.misses++
		return false
	}
	e := el.Value.(*entry)
	if c.now().Sub(e.inserted) > c.ttl {
		c.remove(el)
		c.misses++
		return false
	}
	c.hits++
	// Mark as recently used.
	c.order.MoveToFront(el)
	return true
}

// Mark records an ID as seen, evicting the oldest entries when over capacity.
func (c *Cache) Mark(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[id]; ok {
		c.order.MoveToFront(el)
		return
	}
	c.items[id] = c.order.PushFront(&entry{id: id, inserted: c.now()})
	for c.order.Len() > c.max {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.remove(oldest)
	}
}

func (c *Cache) remove(el *list.Element) {
	e := el.Value.(*entry)
	delete(c.items, e.id)
	c.order.Remove(el)
}

// Len returns the number of live entries (expiring entries may still count
// until touched; this is a bounds check, not an audit).
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Stats returns cache hit/miss counters for operational logging.
func (c *Cache) Stats() (hits, misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

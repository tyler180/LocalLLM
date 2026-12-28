package pipeline

import (
	"sync"
	"time"
)

func timeNow() int64 { return time.Now().Unix() }

// dedupeCache remembers processed message keys for a TTL window. It is
// concurrency-safe: SQS redeliveries and concurrent workers may check the
// same key at the same time.
type dedupeCache struct {
	mu      sync.Mutex
	ttl     int64
	entries map[string]int64 // key -> last-seen unix seconds
}

func newDedupeCache(ttlSeconds int) *dedupeCache {
	if ttlSeconds <= 0 {
		ttlSeconds = 900
	}
	return &dedupeCache{ttl: int64(ttlSeconds), entries: map[string]int64{}}
}

// seen reports whether key was marked within the TTL and, if not, marks it
// now. The mark-then-return pattern makes concurrent duplicate deliveries
// race-safe: only the first caller observes "not seen".
func (d *dedupeCache) seen(key string, now int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.evictLocked(now)
	if ts, ok := d.entries[key]; ok && now-ts < d.ttl {
		return true
	}
	d.entries[key] = now
	return false
}

// mark records key as processed (used when processing succeeded without a
// prior seen() check, e.g. skipped messages).
func (d *dedupeCache) mark(key string, now int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries[key] = now
}

// release removes a key so a failed message can be reprocessed on retry.
func (d *dedupeCache) release(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.entries, key)
}

func (d *dedupeCache) evictLocked(now int64) {
	for k, ts := range d.entries {
		if now-ts >= d.ttl {
			delete(d.entries, k)
		}
	}
}

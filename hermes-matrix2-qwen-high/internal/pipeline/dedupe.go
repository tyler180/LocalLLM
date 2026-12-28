package pipeline

import (
	"context"
	"sync"
	"time"
)

// Deduper suppresses duplicate SQS deliveries. It combines:
//
//   - a completed-result cache (TTL-bounded) so redeliveries of already
//     processed messages are no-ops, and
//   - an in-flight singleflight map so two concurrent deliveries of the same
//     message id share one execution instead of tagging twice.
//
// Only non-failure outcomes are cached: failed messages must remain
// redeliverable so SQS retry and DLQ semantics keep working.
type Deduper struct {
	mu        sync.Mutex
	ttl       time.Duration
	now       func() time.Time
	completed map[string]cacheEntry
	flights   map[string]*flight
}

type cacheEntry struct {
	res Result
	at  time.Time
}

type flight struct {
	done chan struct{}
	res  Result
	err  error
}

// NewDeduper builds a deduper. now is injectable for deterministic tests.
func NewDeduper(ttl time.Duration, now func() time.Time) *Deduper {
	if now == nil {
		now = time.Now
	}
	return &Deduper{
		ttl:       ttl,
		now:       now,
		completed: make(map[string]cacheEntry),
		flights:   make(map[string]*flight),
	}
}

// Do runs fn for key unless the key was already processed (returns the cached
// result, deduped=true) or is currently in flight (waits for it). The bool
// return reports whether the result came from the dedupe cache.
func (d *Deduper) Do(ctx context.Context, key string, fn func(context.Context) (Result, error)) (Result, bool, error) {
	d.mu.Lock()
	if e, ok := d.completed[key]; ok {
		if d.now().Sub(e.at) < d.ttl {
			d.mu.Unlock()
			return e.res, true, nil
		}
		delete(d.completed, key) // expired
	}
	if f, ok := d.flights[key]; ok {
		d.mu.Unlock()
		select {
		case <-f.done:
			return f.res, true, f.err
		case <-ctx.Done():
			return Result{Status: StatusFailure, Reason: "cancelled"}, false, ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	d.flights[key] = f
	d.mu.Unlock()

	res, err := fn(ctx)

	d.mu.Lock()
	delete(d.flights, key)
	if err == nil && res.Status != StatusFailure {
		d.completed[key] = cacheEntry{res: res, at: d.now()}
	}
	d.mu.Unlock()

	f.res, f.err = res, err
	close(f.done)
	return res, false, err
}

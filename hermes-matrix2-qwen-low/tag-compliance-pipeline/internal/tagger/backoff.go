package tagger

import (
	"context"
	"math"
	"time"
)

const baseBackoff = 10 * time.Millisecond

// backoff returns a channel that closes after attempt (1-based) exponential backoff.
// It fires early on context cancellation so callers stay responsive.
func backoff(ctx context.Context, attempt int) <-chan struct{} {
	ch := make(chan struct{})
	d := time.Duration(float64(baseBackoff) * math.Pow(2, float64(attempt-1)))
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
		close(ch)
	}()
	return ch
}

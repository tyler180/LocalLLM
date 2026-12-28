// Package retry implements bounded exponential backoff with jitter for
// throttling-class AWS errors. It is intentionally small: only errors
// that retrying can plausibly fix (throttling, request limits, transient
// 5xx) are retried, everything else fails fast so the SQS record can be
// reported as a batch-item failure instead of burning attempts.
package retry

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"time"
)

// Options bounds a retry loop.
type Options struct {
	MaxAttempts int           // total attempts including the first
	BaseDelay   time.Duration // first backoff delay
	MaxDelay    time.Duration // backoff cap
}

// DefaultOptions: 4 attempts, 100ms base, 2s cap.
func DefaultOptions() Options {
	return Options{MaxAttempts: 4, BaseDelay: 100 * time.Millisecond, MaxDelay: 2 * time.Second}
}

// APIError is the minimal shape of an AWS SDK v2 API error.
type APIError interface {
	error
	ErrorCode() string
}

// IsRetryable reports whether err looks like throttling / transient
// unavailability. It matches on the SDK error code when available and on
// the message text as a fallback (useful for fakes and wrapped errors).
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var apiErr APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "Throttling", "ThrottlingException", "RequestLimitExceeded",
			"RequestThrottled", "TooManyRequestsException", "ServiceUnavailable",
			"InternalError", "InternalServiceError", "RequestTimeout":
			return true
		}
	}
	msg := err.Error()
	for _, needle := range []string{
		"Throttling", "RequestLimitExceeded", "TooManyRequests",
		"ServiceUnavailable", "Rate exceeded", "Throttled",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// Do runs fn, retrying retryable errors with exponential backoff and
// jitter until MaxAttempts is exhausted or ctx is done. The context is
// checked before every attempt and before every sleep; a cancelled
// context aborts immediately and returns the context error.
func Do(ctx context.Context, opts Options, fn func(context.Context) error) error {
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = fn(ctx)
		if lastErr == nil {
			return nil
		}
		if !IsRetryable(lastErr) || attempt == opts.MaxAttempts {
			return lastErr
		}
		delay := opts.BaseDelay << uint(attempt-1)
		if delay > opts.MaxDelay || delay <= 0 {
			delay = opts.MaxDelay
		}
		// Full jitter: sleep a random fraction of the computed delay.
		if delay > 0 {
			delay = time.Duration(rand.Int63n(int64(delay) + 1))
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

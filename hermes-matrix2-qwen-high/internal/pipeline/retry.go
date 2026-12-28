package pipeline

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Sleeper sleeps for d or until ctx is done. It is injectable so tests do not
// pay real backoff costs.
type Sleeper func(ctx context.Context, d time.Duration) error

// SleepWithContext is the production Sleeper.
func SleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var throttleCodes = map[string]bool{
	"Throttling":                     true,
	"ThrottlingException":            true,
	"ThrottledException":             true,
	"RequestThrottled":               true,
	"RequestLimitExceeded":           true,
	"SlowDown":                       true,
	"TooManyRequestsException":       true,
	"TransactionInProgressException": true,
}

// IsThrottle reports whether err is a throttling error from any AWS service.
// It checks smithy.APIError codes first, then falls back to message matching
// so wrapped or non-typed errors are still retried.
func IsThrottle(err error) bool {
	if err == nil {
		return false
	}
	var apiErr interface{ ErrorCode() string }
	if errors.As(err, &apiErr) && throttleCodes[apiErr.ErrorCode()] {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "Throttling") ||
		strings.Contains(msg, "SlowDown") ||
		strings.Contains(msg, "RequestLimitExceeded")
}

// WithRetry runs fn, retrying only throttling errors with exponential backoff
// (100ms base, 5s cap). Non-throttle errors return immediately. Cancellation
// during backoff aborts the retry loop. After the budget is exhausted the last
// error is returned so the caller can report a partial batch failure.
func WithRetry(ctx context.Context, sleeper Sleeper, maxRetries int, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !IsThrottle(lastErr) {
			return lastErr
		}
		if attempt == maxRetries {
			break
		}
		delay := time.Duration(100*(1<<uint(attempt))) * time.Millisecond
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
		if err := sleeper(ctx, delay); err != nil {
			return err // context cancelled during backoff
		}
	}
	return lastErr
}

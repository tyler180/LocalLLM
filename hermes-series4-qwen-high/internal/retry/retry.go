// Package retry classifies transient AWS failures and retries operations with
// exponential backoff and jitter.
//
// Retry semantics of the pipeline as a whole:
//
//   - Transient API errors (throttling, 5xx-class codes, timeouts) are retried
//     in-process up to MaxAttempts with exponential backoff + jitter.
//   - If they still fail, the SQS message is reported as a batch item failure
//     (ReportBatchItemFailures), so successful messages in the batch are
//     deleted while the failed one is redelivered after the visibility
//     timeout. After MaxReceiveCount deliveries the message lands on the DLQ.
//   - Permanent errors (malformed messages, resources that no longer exist,
//     access denied) are acknowledged and logged; redelivering them cannot
//     help. They surface through ERROR logs / metric filters / alarms instead.
package retry

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"net"
	"time"

	"github.com/aws/smithy-go"
)

// retryableCodes are AWS error codes treated as transient.
var retryableCodes = map[string]bool{
	"RequestLimitExceeded":      true,
	"Throttling":                true,
	"ThrottlingException":       true,
	"ThrottledException":        true,
	"RequestThrottled":          true,
	"RequestThrottledException": true,
	"TooManyRequestsException":  true,
	"SlowDown":                  true,
	"InternalFailure":           true,
	"InternalError":             true,
	"ServiceUnavailable":        true,
	"RequestTimeout":            true,
	"RequestTimeoutException":   true,
	"EC2ThrottledException":     true,
}

// IsRetryable reports whether err looks like a transient AWS failure worth
// retrying or redelivering. Context cancellation/deadline errors are NOT
// retryable here (the caller decides how to handle cancellation); the
// pipeline treats them as retryable-for-redelivery separately.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return retryableCodes[apiErr.ErrorCode()]
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}

// Do runs fn, retrying retryable errors with exponential backoff and jitter.
// Non-retryable errors and successful runs return immediately. If the context
// is cancelled while waiting, Do returns ctx.Err() without calling fn again.
func Do(ctx context.Context, attempts int, base, max time.Duration, fn func(context.Context) error) error {
	if attempts < 1 {
		attempts = 1
	}
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(ctx); err == nil {
			return nil
		}
		if !IsRetryable(err) {
			return err
		}
		if i == attempts-1 {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		delay := backoff(base, max, i)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

// backoff returns base * 2^attempt capped at max, with ±25% jitter.
func backoff(base, max time.Duration, attempt int) time.Duration {
	d := time.Duration(float64(base) * math.Pow(2, float64(attempt)))
	if d > max || d <= 0 {
		d = max
	}
	jitter := 0.75 + 0.5*rand.Float64()
	return time.Duration(float64(d) * jitter)
}

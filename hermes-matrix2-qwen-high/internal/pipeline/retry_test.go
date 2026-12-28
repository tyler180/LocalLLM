package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"tag-compliance/internal/pipeline"
)

func TestIsThrottle(t *testing.T) {
	if !pipeline.IsThrottle(throttleError{}) {
		t.Error("typed throttle error must be detected")
	}
	if !pipeline.IsThrottle(fmt.Errorf("wrapped: %w", throttleError{})) {
		t.Error("wrapped throttle error must be detected")
	}
	if !pipeline.IsThrottle(errors.New("RequestLimitExceeded: limit")) {
		t.Error("message-based throttle must be detected")
	}
	if pipeline.IsThrottle(errors.New("AccessDenied")) {
		t.Error("non-throttle error must not match")
	}
	if pipeline.IsThrottle(nil) {
		t.Error("nil must not match")
	}
}

func TestWithRetrySucceedsAfterThrottle(t *testing.T) {
	attempts := 0
	err := pipeline.WithRetry(context.Background(), noSleep, 3, func() error {
		attempts++
		if attempts < 3 {
			return throttleError{}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestWithRetryStopsOnNonThrottle(t *testing.T) {
	attempts := 0
	err := pipeline.WithRetry(context.Background(), noSleep, 5, func() error {
		attempts++
		return errors.New("AccessDenied")
	})
	if err == nil || attempts != 1 {
		t.Errorf("attempts = %d err = %v; expected immediate stop", attempts, err)
	}
}

func TestWithRetryExhaustsBudget(t *testing.T) {
	attempts := 0
	err := pipeline.WithRetry(context.Background(), noSleep, 2, func() error {
		attempts++
		return throttleError{}
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if attempts != 3 { // initial + 2 retries
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestWithRetryRespectsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts := 0
	err := pipeline.WithRetry(ctx, func(ctx context.Context, d time.Duration) error {
		return ctx.Err()
	}, 3, func() error {
		attempts++
		return throttleError{}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 (cancelled during first backoff)", attempts)
	}
}

func noSleep(_ context.Context, _ time.Duration) error { return nil }

package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeAPIError struct{ code string }

func (e fakeAPIError) Error() string     { return e.code }
func (e fakeAPIError) ErrorCode() string { return e.code }

func TestDoRetriesThrottlingThenSucceeds(t *testing.T) {
	attempts := 0
	err := Do(context.Background(), Options{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}, func(context.Context) error {
		attempts++
		if attempts < 3 {
			return fakeAPIError{"ThrottlingException"}
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("err=%v attempts=%d", err, attempts)
	}
}

func TestDoDoesNotRetryNonRetryable(t *testing.T) {
	attempts := 0
	err := Do(context.Background(), Options{MaxAttempts: 4, BaseDelay: time.Millisecond}, func(context.Context) error {
		attempts++
		return errors.New("AccessDenied")
	})
	if err == nil || attempts != 1 {
		t.Fatalf("err=%v attempts=%d", err, attempts)
	}
}

func TestDoExhaustsAttempts(t *testing.T) {
	attempts := 0
	err := Do(context.Background(), Options{MaxAttempts: 2, BaseDelay: time.Millisecond}, func(context.Context) error {
		attempts++
		return fakeAPIError{"Throttling"}
	})
	if err == nil || attempts != 2 {
		t.Fatalf("err=%v attempts=%d", err, attempts)
	}
}

func TestDoRespectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	err := Do(ctx, Options{MaxAttempts: 3}, func(context.Context) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Fatalf("cancelled ctx: err=%v called=%v", err, called)
	}
}

func TestIsRetryableByMessage(t *testing.T) {
	if !IsRetryable(errors.New("RequestLimitExceeded: slow down")) {
		t.Fatal("message-based throttling must be retryable")
	}
}

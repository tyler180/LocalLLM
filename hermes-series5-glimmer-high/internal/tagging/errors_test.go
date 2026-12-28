package tagging

import (
	"errors"
	"testing"
)

type fakeAPIError struct{ code string }

func (e fakeAPIError) Error() string     { return e.code }
func (e fakeAPIError) ErrorCode() string { return e.code }

func TestErrorClassification(t *testing.T) {
	if !IsRetryable(fakeAPIError{"ThrottlingException"}) {
		t.Fatal("throttling should be retryable")
	}
	if IsRetryable(fakeAPIError{"InvalidInstanceID.NotFound"}) {
		t.Fatal("not-found should not be retryable")
	}
	if !IsNotFound(fakeAPIError{"DBInstanceNotFound"}) {
		t.Fatal("DBInstanceNotFound should be not-found")
	}
	if !IsRetryable(errors.New("something exploded")) {
		t.Fatal("unknown errors default to retryable")
	}
	if IsRetryable(nil) {
		t.Fatal("nil error is not retryable")
	}
}

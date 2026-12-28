package awsclient

import (
	"errors"
	"testing"
	"time"
)

func TestClassifyAWSErrorThrottle(t *testing.T) {
	cases := []error{
		errors.New("ThrottlingException: Rate exceeded"),
		errors.New("RequestLimitExceeded: Please reduce your request rate"),
		errors.New("TooManyRequestsException"),
		errors.New("slow down"),
		errors.New("operation timeout exceeded"),
	}
	for _, err := range cases {
		if !errors.Is(classifyAWSError(err), ErrThrottled) {
			t.Errorf("%v not classified as throttled", err)
		}
	}
}

func TestClassifyAWSErrorNotFound(t *testing.T) {
	cases := []error{
		errors.New("InvalidInstanceID.NotFound: The instance ID 'i-x' does not exist"),
		errors.New("InvalidVolume.NotFound"),
		errors.New("DBInstanceNotFound"),
	}
	for _, err := range cases {
		if !errors.Is(classifyAWSError(err), ErrResourceNotFound) {
			t.Errorf("%v not classified as not-found", err)
		}
	}
}

func TestClassifyAWSErrorOther(t *testing.T) {
	err := classifyAWSError(errors.New("AccessDenied: not authorized"))
	if errors.Is(err, ErrThrottled) || errors.Is(err, ErrResourceNotFound) {
		t.Errorf("unexpected classification: %v", err)
	}
}

func TestRetryBackoffGrowsAndCaps(t *testing.T) {
	if RetryBackoff(1) >= RetryBackoff(2) {
		t.Error("backoff should grow")
	}
	if RetryBackoff(50) > 20*time.Second {
		t.Error("backoff should cap at 20s")
	}
}

package awsclients

import (
	"errors"
	"testing"

	"github.com/aws/smithy-go"
)

type fakeAPIError struct{ code string }

func (e fakeAPIError) Error() string                 { return e.code }
func (e fakeAPIError) ErrorCode() string             { return e.code }
func (e fakeAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }
func (e fakeAPIError) ErrorMessage() string          { return e.code }

func TestIsRetryableClassification(t *testing.T) {
	if !IsRetryable(fakeAPIError{"Throttling"}) {
		t.Fatal("Throttling not retryable")
	}
	if !IsRetryable(fakeAPIError{"RequestLimitExceeded"}) {
		t.Fatal("RequestLimitExceeded not retryable")
	}
	if IsRetryable(fakeAPIError{"AccessDenied"}) {
		t.Fatal("AccessDenied marked retryable")
	}
	if IsRetryable(errors.New("boom")) {
		t.Fatal("generic error marked retryable")
	}
	if !IsNotFound(fakeAPIError{"InvalidInstanceID.NotFound"}) {
		t.Fatal("InvalidInstanceID.NotFound not detected")
	}
	if !IsNotFound(fakeAPIError{"DBInstanceNotFound"}) {
		t.Fatal("DBInstanceNotFound not detected")
	}
}

package awsclient

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// Compile check: the stub must satisfy smithy.APIError.
var _ smithy.APIError = (*apiErrorStub)(nil)

// apiErrorStub implements smithy.APIError for offline testing.
type apiErrorStub struct {
	code string
}

func (e *apiErrorStub) Error() string                 { return "API error " + e.code }
func (e *apiErrorStub) ErrorCode() string             { return e.code }
func (e *apiErrorStub) ErrorMessage() string          { return "stub" }
func (e *apiErrorStub) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestIsThrottle(t *testing.T) {
	throttles := []string{
		"Throttling",
		"ThrottlingException",
		"RequestLimitExceeded",
		"SlowDown",
		"TooManyRequestsException",
	}
	for _, code := range throttles {
		if !IsThrottle(&apiErrorStub{code: code}) {
			t.Errorf("IsThrottle(%s) = false, want true", code)
		}
	}

	nonThrottles := []string{
		"InvalidInstanceID.NotFound",
		"AuthFailure",
		"InvalidParameterCombination",
	}
	for _, code := range nonThrottles {
		if IsThrottle(&apiErrorStub{code: code}) {
			t.Errorf("IsThrottle(%s) = true, want false", code)
		}
	}

	if IsThrottle(nil) {
		t.Error("IsThrottle(nil) = true")
	}
	if IsThrottle(errors.New("some random failure")) {
		t.Error("plain error classified as throttle")
	}
	// Message-based fallback for wrapped errors.
	wrapped := fmt.Errorf("call failed: %w", errors.New("ThrottlingException: rate exceeded"))
	if !IsThrottle(wrapped) {
		t.Error("wrapped throttle message not detected")
	}
}

func TestTagMapHelpers(t *testing.T) {
	in := []types.Tag{
		{Key: strPtr("environment"), Value: strPtr("dev")},
		{Key: strPtr("managedby"), Value: strPtr("platform")},
	}
	m := ec2TagMap(in)
	if m["environment"] != "dev" || m["managedby"] != "platform" {
		t.Errorf("ec2TagMap = %v", m)
	}
	out := toSDKTags(map[string]string{"a": "b"})
	if len(out) != 1 || *out[0].Key != "a" || *out[0].Value != "b" {
		t.Errorf("toSDKTags = %v", out)
	}
}

func strPtr(s string) *string { return &s }

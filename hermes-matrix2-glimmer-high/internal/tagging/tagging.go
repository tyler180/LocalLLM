// Package tagging defines the boundary between the Lambda handler and AWS
// tagging APIs. Tests use a fake; production uses the SDK v2 implementation
// in real.go.
package tagging

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"tag-compliance/internal/compliance"
)

// Request is one tagging operation for one resource in one account/region.
type Request struct {
	AccountID  string
	Region     string
	Kind       compliance.ResourceKind
	ResourceID string
	Tags       map[string]string
	RoleARN    string // non-empty when tagging cross-account via AssumeRole
}

// Tagger applies tags to a single resource. Implementations must respect
// context cancellation and must not swallow throttling / not-found errors:
// the handler classifies them for retry vs. batch-item failure.
type Tagger interface {
	TagResources(ctx context.Context, req Request) error
}

// --- error classification (shared by handler retry logic and real tagger) ---

// APIErrorLike is satisfied by smithy-go API errors.
type apiErrorLike interface{ ErrorCode() string }

func errorCode(err error) string {
	var ae apiErrorLike
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

var throttlingCodes = []string{
	"Throttling", "ThrottlingException", "RequestLimitExceeded",
	"TooManyRequests", "ServiceUnavailable", "RequestThrottled",
	"ProvisionedThroughputExceededException", "SlowDown",
}

var notFoundCodes = []string{
	"InvalidInstanceID.NotFound", "InvalidVolumeID.NotFound",
	"DBInstanceNotFoundFault", "NotFound", "ResourceNotFound",
	"InvalidID.NotFound", "InvalidInstance.NotFound",
}

// IsThrottling reports whether err looks like a retryable throttle.
func IsThrottling(err error) bool {
	if err == nil {
		return false
	}
	code := errorCode(err)
	if code != "" {
		for _, c := range throttlingCodes {
			if code == c || strings.Contains(code, c) {
				return true
			}
		}
		if code == "429" || code == "503" {
			return true
		}
	}
	msg := err.Error()
	for _, marker := range []string{"Throttling", "RequestLimitExceeded", "TooManyRequests", "rate exceeded", "status code: 429", "status code: 503"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// IsNotFound reports whether the target resource does not (yet) exist.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	code := errorCode(err)
	if code != "" {
		for _, c := range notFoundCodes {
			if code == c || strings.Contains(code, "NotFound") {
				return true
			}
		}
	}
	return strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "does not exist")
}

// IsRetryable: throttling, 5xx-style service errors and not-found (a
// CloudTrail event can arrive before the resource is taggable) are
// retried internally and then reported as batch-item failures so SQS
// redelivers. Malformed input, unknown accounts and allowlist denials are
// classified by the handler itself and never reach this function.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if IsThrottling(err) || IsNotFound(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "status code: 5") || strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "timeout") || strings.Contains(msg, "Timeout")
}

// RetryableError wraps an error that should be retried.
type RetryableError struct{ Err error }

func (e *RetryableError) Error() string { return fmt.Sprintf("retryable: %v", e.Err) }
func (e *RetryableError) Unwrap() error { return e.Err }

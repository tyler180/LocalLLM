// Package errs defines the error taxonomy used across the tag compliance
// pipeline and the classifier that maps errors onto SQS retry semantics.
//
// Retry semantics:
//
//   - Permanent errors (malformed messages, policy violations, resources that
//     no longer exist) are logged and dropped: the handler does NOT return
//     them as batch item failures, so SQS deletes them after the visibility
//     timeout expires. Retrying them would never succeed.
//   - Retryable errors (throttling, transient API faults, unknown errors) are
//     returned as SQS batch item failures so only those messages are
//     redelivered, up to the queue redrive policy, then land on the DLQ.
package errs

import (
	"errors"
	"fmt"
	"strings"

	smithy "github.com/aws/smithy-go"
)

// Category is the retry disposition of an error.
type Category int

const (
	// Unknown means we could not classify; callers should treat it as retryable.
	Unknown Category = iota
	// Permanent means retrying will not help.
	Permanent
	// Retryable means redelivery may succeed.
	Retryable
)

// MalformedError indicates a message we cannot parse or that violates the
// envelope contract. Never retryable.
type MalformedError struct {
	Reason string
	Err    error
}

func (e *MalformedError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("malformed message: %s: %v", e.Reason, e.Err)
	}
	return "malformed message: " + e.Reason
}

func (e *MalformedError) Unwrap() error { return e.Err }

// PolicyError indicates the event is well-formed but the pipeline policy
// rejects it (unknown account, environment not in the allowlist, missing
// cross-account role authorization). Never retryable.
type PolicyError struct {
	Reason string
}

func (e *PolicyError) Error() string { return "policy violation: " + e.Reason }

// NotFoundError indicates the target resource does not exist (e.g. the volume
// was deleted between creation and tagging). Never retryable.
type NotFoundError struct {
	ResourceID string
	Code       string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("resource %s not found (%s)", e.ResourceID, e.Code)
}

// RetryableError wraps a transient fault explicitly recognized by adapters.
type RetryableError struct {
	Code string
	Err  error
}

func (e *RetryableError) Error() string {
	return fmt.Sprintf("retryable error (%s): %v", e.Code, e.Err)
}

func (e *RetryableError) Unwrap() error { return e.Err }

// throttleCodes are AWS error codes that indicate rate limiting.
var throttleCodes = map[string]struct{}{
	"throttling":                             {},
	"throttlingexception":                    {},
	"throttledexception":                     {},
	"throttledexceptionfault":                {},
	"requestlimitexceeded":                   {},
	"requestthrottled":                       {},
	"requestthrottledexception":              {},
	"toomanyrequestsexception":               {},
	"slowdown":                               {},
	"transactioninprogressexception":         {},
	"provisionedthroughputexceededexception": {},
	"ec2throttledexception":                  {},
	"toomanyrequests":                        {},
	"limitexceededexception":                 {},
}

func isThrottleCode(code string) bool {
	_, ok := throttleCodes[strings.ToLower(code)]
	return ok
}

func isNotFoundCode(code string) bool {
	lc := strings.ToLower(code)
	return strings.Contains(lc, "notfound") || strings.Contains(lc, "doesnotexist")
}

// Classify maps an error to a retry category. It understands the pipeline's
// own error types and AWS smithy API errors.
func Classify(err error) Category {
	if err == nil {
		return Unknown
	}
	var malformed *MalformedError
	if errors.As(err, &malformed) {
		return Permanent
	}
	var policy *PolicyError
	if errors.As(err, &policy) {
		return Permanent
	}
	var notFound *NotFoundError
	if errors.As(err, &notFound) {
		return Permanent
	}
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return Retryable
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		if isThrottleCode(code) {
			return Retryable
		}
		if isNotFoundCode(code) {
			return Permanent
		}
		// Unknown API error codes: retry, the SDK already exhausted its own
		// retries before we see it, but transient service faults exist.
		return Retryable
	}
	return Retryable
}

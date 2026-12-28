// Package tagging defines the resource-tagging abstraction used by the
// handler. The production implementation talks to EC2/RDS in a source
// account (via an allowlisted AssumeRole) using AWS SDK v2; tests use a
// fake. Errors are classified so the handler can distinguish retryable
// throttling from terminal "resource not found" failures.
package tagging

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"tagcompliance/internal/eventparse"
)

// Tagger reads and writes tags for one resource in a source account/region.
type Tagger interface {
	// GetTags returns the resource's current tags. A missing resource
	// returns an error wrapping ErrNotFound.
	GetTags(ctx context.Context, ref eventparse.ResourceRef) (map[string]string, error)
	// ApplyTags sets the given tags (only the entries passed in).
	ApplyTags(ctx context.Context, ref eventparse.ResourceRef, tags map[string]string) error
}

// ErrNotFound marks a resource that does not exist (deleted, or the
// create event arrived before the resource is visible). It is terminal:
// retrying the same event will not conjure the resource, so the handler
// logs and drops the message rather than failing the batch item.
var ErrNotFound = errors.New("resource not found")

// NotFoundf builds a NotFound error for ref.
func NotFoundf(ref eventparse.ResourceRef, err error) error {
	return fmt.Errorf("%w: %s %s: %v", ErrNotFound, ref.Kind, ref.ID, err)
}

// IsNotFound reports whether err is a terminal not-found failure.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// IsRetryable reports whether an AWS-style error is worth retrying:
// throttling, request limits, and transient 5xx/service-unavailable.
// It recognises SDK v2 error codes (via an ErrorCode() string method),
// HTTP status codes, and plain-text markers from fakes.
func IsRetryable(err error) bool {
	if err == nil || IsNotFound(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	if ce, ok := err.(interface{ ErrorCode() string }); ok {
		switch ce.ErrorCode() {
		case "Throttling", "ThrottlingException", "ThrottledException",
			"RequestLimitExceeded", "TooManyRequestsException",
			"ServiceUnavailable", "ServiceUnavailableException",
			"InternalError", "InternalFailure", "RequestTimeout":
			return true
		}
	}
	msg := err.Error()
	for _, marker := range []string{
		"Throttling", "RequestLimitExceeded", "TooManyRequests",
		"ServiceUnavailable", "request limit exceeded",
		"503", "429", "TooManyRequestsException",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

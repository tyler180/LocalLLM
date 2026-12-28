// Package pipelineerr classifies processing errors so the SQS handler can
// decide between retrying a message (batch item failure -> redrive -> DLQ)
// and dropping it (missing resource, malformed event).
package pipelineerr

import (
	"errors"
	"fmt"
)

// Classification describes how a processing error should be handled.
type Classification int

const (
	// Unknown means the error was not explicitly classified.
	Unknown Classification = iota
	// ClassRetryable errors should fail the batch item so SQS redelivers the
	// message (throttling, transient AWS failures, cancellation, config
	// gaps that operators may fix).
	ClassRetryable
	// ClassPermanent errors should not be retried; the message is dropped after
	// being logged.
	ClassPermanent
	// ClassMissingResource means the target resource no longer exists. The event
	// is dropped; retrying will never succeed.
	ClassMissingResource
)

func (c Classification) String() string {
	switch c {
	case ClassRetryable:
		return "retryable"
	case ClassPermanent:
		return "permanent"
	case ClassMissingResource:
		return "missing-resource"
	default:
		return "unknown"
	}
}

// Error is a classified error.
type Error struct {
	Class Classification
	Op    string
	Err   error
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s error in %s: %v", e.Class, e.Op, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Retryable wraps err as a retryable failure for op.
func Retryable(op string, err error) error {
	return &Error{Class: ClassRetryable, Op: op, Err: err}
}

// Permanent wraps err as a non-retryable failure for op.
func Permanent(op string, err error) error {
	return &Error{Class: ClassPermanent, Op: op, Err: err}
}

// MissingResource wraps err as a missing-resource outcome for op.
func MissingResource(op string, err error) error {
	return &Error{Class: ClassMissingResource, Op: op, Err: err}
}

// Classify returns the classification carried by err, or Unknown.
func Classify(err error) Classification {
	if err == nil {
		return Unknown
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Class
	}
	return Unknown
}

// IsRetryable reports whether err should cause an SQS batch item failure.
func IsRetryable(err error) bool { return Classify(err) == ClassRetryable }

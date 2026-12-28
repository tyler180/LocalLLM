package policy

import (
	"context"
	"errors"
	"strings"
)

// ClassKind is the SQS redrive classification for a processing error.
type ClassKind int

const (
	// ClassOK: processed (or intentionally skipped) — ack the message.
	ClassOK ClassKind = iota
	// ClassTransient: retry (throttling, transient AWS errors). The message
	// stays visible, is redelivered, and lands on the DLQ once
	// maxReceiveCount is exhausted.
	ClassTransient
	// ClassPermanent: do not retry (malformed event, unmapped account,
	// missing required derivation). Reported as a batch failure so operators
	// see it, but redrive is pointless — it still burns receive count and
	// ends on the DLQ for triage.
	ClassPermanent
	// ClassGone: resource no longer exists — ack and log; retrying can never
	// succeed.
	ClassGone
)

func (k ClassKind) String() string {
	switch k {
	case ClassOK:
		return "ok"
	case ClassTransient:
		return "transient"
	case ClassPermanent:
		return "permanent"
	case ClassGone:
		return "gone"
	}
	return "unknown"
}

// ClassifyError maps an error to redrive semantics based on its type or its
// message content (AWS API errors surface as service-specific types or
// messages; we match on the stable error-code strings).
func ClassifyError(err error) ClassKind {
	if err == nil {
		return ClassOK
	}
	// Cancellation/deadline: the batch will be redelivered; treat as
	// transient so nothing is silently dropped.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ClassTransient
	}
	var cfg *ConfigError
	if errors.As(err, &cfg) {
		return ClassPermanent
	}
	var unattr *UnattributableError
	if errors.As(err, &unattr) {
		return ClassPermanent
	}
	msg := err.Error()
	low := strings.ToLower(msg)

	// Missing resources: ack, retry is futile.
	for _, code := range []string{
		"InvalidVolume.NotFound", "InvalidInstanceID.NotFound",
		"InvalidDBInstanceID.NotFound", "DBInstanceNotFound",
		"InvalidDBClusterID.NotFound", "DBClusterNotFoundFault",
	} {
		if strings.Contains(msg, code) {
			return ClassGone
		}
	}

	// Throttling and transient faults: retry until DLQ.
	for _, code := range []string{
		"Throttling", "ThrottlingException", "RequestLimitExceeded",
		"SlowDown", "EC2ThrottledException", "RequestThrottled",
		"InternalError", "InternalFailure", "ServiceUnavailable",
		"RequestTimeout", "TooManyRequestsException",
	} {
		if strings.Contains(low, code) || strings.Contains(msg, code) {
			return ClassTransient
		}
	}
	return ClassPermanent
}

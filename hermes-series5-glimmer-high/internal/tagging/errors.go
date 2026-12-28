package tagging

import (
	"errors"
	"strings"
)

// codeError is implemented by AWS SDK v2 API errors (smithy APIError).
type codeError interface {
	ErrorCode() string
}

// IsRetryable reports whether an AWS API error is worth retrying. Throttling
// and transient 5xx errors are retryable; everything else is treated as
// retryable by default in the processor except explicitly non-retryable
// categories (not-found, validation), because an unknown error may be
// transient and the SQS redrive policy + DLQ bounds the cost.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if IsNotFound(err) || IsValidation(err) {
		return false
	}
	if c, ok := asCodeError(err); ok {
		switch c.ErrorCode() {
		case "Throttling", "ThrottlingException", "ThrottledException",
			"RequestLimitExceeded", "TooManyRequestsException",
			"ServiceUnavailable", "ServiceUnavailableException",
			"RequestThrottled", "RequestThrottledException",
			"PriorRequestNotComplete", "InternalError", "InternalServerError":
			return true
		}
	}
	msg := err.Error()
	for _, s := range []string{"Throttling", "RequestLimitExceeded", "TooManyRequests", "ServiceUnavailable", "throttl"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return true // unknown errors: let SQS redrive, DLQ bounds retries
}

func asCodeError(err error) (codeError, bool) {
	var ce codeError
	if errors.As(err, &ce) {
		return ce, true
	}
	return nil, false
}

// IsNotFound reports whether the resource no longer exists (e.g. a volume
// deleted between the CloudTrail event and processing). Such messages are
// consumed, not retried: the resource will never reappear.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if c, ok := asCodeError(err); ok {
		switch c.ErrorCode() {
		case "InvalidInstanceID.NotFound", "InvalidVolume.NotFound",
			"InvalidVolumeID.NotFound", "DBInstanceNotFound",
			"DBInstanceNotFoundException", "ResourceNotFoundException",
			"InvalidDBInstanceID.NotFound", "NoSuchEntity", "NotFoundException":
			return true
		}
	}
	return strings.Contains(err.Error(), "NotFound")
}

// IsValidation reports client-side / validation errors that retrying cannot fix.
func IsValidation(err error) bool {
	if err == nil {
		return false
	}
	if c, ok := asCodeError(err); ok {
		switch c.ErrorCode() {
		case "InvalidParameterValue", "ValidationException", "InvalidParameter",
			"InvalidInput", "InvalidRequestException":
			return true
		}
	}
	return false
}

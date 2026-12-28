package awsclients

import (
	"errors"
	"net"
	"strings"

	"github.com/aws/smithy-go"
)

// IsRetryable reports whether an AWS error is worth redelivering: HTTP
// 429/503/500, throttling codes, and transient network failures. Any
// other error is treated as permanent (not retried by SQS redrive).
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		switch code {
		case "Throttling", "ThrottlingException", "ThrottledException",
			"RequestLimitExceeded", "TooManyRequestsException",
			"ServiceUnavailable", "ServiceUnavailableException",
			"InternalError", "InternalFailure", "InternalServerError",
			"RequestTimeout", "TimeoutError":
			return true
		}
		if opErr, ok := err.(*smithy.OperationError); ok {
			_ = opErr
		}
		// smithy.APIError may carry HTTP status via an underlying
		// smithygo response in newer SDKs; fall through to string check.
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, " 429") || strings.Contains(msg, " 503") || strings.Contains(msg, " 500") {
			return true
		}
		if strings.Contains(msg, "throttl") || strings.Contains(msg, "rate exceeded") {
			return true
		}
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "throttl") || strings.Contains(msg, "serviceunavailable") {
		return true
	}
	return false
}

// IsNotFound reports whether an AWS error means the resource is gone.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidInstanceID.NotFound", "InvalidVolumeID.NotFound",
			"InvalidDBInstanceID.NotFound", "DBInstanceNotFound",
			"ResourceNotFoundException", "NotFoundException":
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "notfound") || strings.Contains(msg, "not found")
}

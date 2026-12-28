package errs

import (
	"errors"
	"testing"

	smithy "github.com/aws/smithy-go"
)

type fakeAPIErr struct{ code string }

func (e *fakeAPIErr) Error() string                 { return e.code }
func (e *fakeAPIErr) ErrorCode() string             { return e.code }
func (e *fakeAPIErr) ErrorMessage() string          { return e.code }
func (e *fakeAPIErr) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want Category
	}{
		{"nil", nil, Unknown},
		{"malformed", &MalformedError{Reason: "bad json"}, Permanent},
		{"policy", &PolicyError{Reason: "unknown account"}, Permanent},
		{"not found", &NotFoundError{ResourceID: "vol-1", Code: "InvalidVolume.NotFound"}, Permanent},
		{"wrapped malformed", errors.Join(errors.New("x"), &MalformedError{Reason: "y"}), Permanent},
		{"explicit retryable", &RetryableError{Code: "c", Err: errors.New("e")}, Retryable},
		{"throttle code", &fakeAPIErr{code: "ThrottlingException"}, Retryable},
		{"slow down", &fakeAPIErr{code: "SlowDown"}, Retryable},
		{"request limit", &fakeAPIErr{code: "RequestLimitExceeded"}, Retryable},
		{"notfound code", &fakeAPIErr{code: "InvalidDBInstanceNotFound"}, Permanent},
		{"unknown api code", &fakeAPIErr{code: "InternalError"}, Retryable},
		{"plain error", errors.New("boom"), Retryable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got != tc.want {
				t.Errorf("Classify(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

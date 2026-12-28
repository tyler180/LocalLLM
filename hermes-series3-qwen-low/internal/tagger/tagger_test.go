package tagger

import (
	"errors"
	"testing"

	smithy "github.com/aws/smithy-go"

	"github.com/example/tag-compliance-pipeline/internal/errs"
	"github.com/example/tag-compliance-pipeline/internal/events"
)

func TestARNFor(t *testing.T) {
	arn := ARNFor(events.KindDBInstance, "333333333333", "us-west-2", "orders-db")
	if arn != "arn:aws:rds:us-west-2:333333333333:db:orders-db" {
		t.Errorf("arn = %s", arn)
	}
	// EC2 kinds use bare IDs (CreateTags accepts them).
	if got := ARNFor(events.KindInstance, "1", "r", "i-1"); got != "i-1" {
		t.Errorf("instance arn = %s", got)
	}
	if got := ARNFor(events.KindVolume, "1", "r", "vol-1"); got != "vol-1" {
		t.Errorf("volume arn = %s", got)
	}
}

type apiErr struct{ code string }

func (e *apiErr) Error() string                 { return e.code }
func (e *apiErr) ErrorCode() string             { return e.code }
func (e *apiErr) ErrorMessage() string          { return e.code }
func (e *apiErr) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestClassifyMapsAWSCodes(t *testing.T) {
	// Not-found becomes a permanent NotFoundError.
	err := classify(&apiErr{code: "InvalidVolume.NotFound"}, "vol-1")
	var nf *errs.NotFoundError
	if !errors.As(err, &nf) || nf.ResourceID != "vol-1" {
		t.Fatalf("classify(notfound) = %v", err)
	}
	if errs.Classify(err) != errs.Permanent {
		t.Error("notfound must classify permanent")
	}

	// Throttle becomes retryable with the code preserved.
	err = classify(&apiErr{code: "ThrottlingException"}, "i-1")
	if errs.Classify(err) != errs.Retryable {
		t.Errorf("classify(throttle) = %v", errs.Classify(err))
	}
	var re *errs.RetryableError
	if !errors.As(err, &re) || re.Code != "ThrottlingException" {
		t.Errorf("code not preserved: %v", err)
	}

	// nil passes through.
	if classify(nil, "x") != nil {
		t.Error("classify(nil) must be nil")
	}
}

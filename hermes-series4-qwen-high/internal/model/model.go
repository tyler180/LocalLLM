// Package model holds the domain types shared across the tag compliance
// pipeline. It deliberately has no dependencies on AWS SDK packages so the
// whole pipeline can be exercised offline in unit tests.
package model

import "time"

// Decision describes the outcome of processing a single SQS message.
type Decision string

const (
	// DecisionTagged means tags were applied (enforce mode).
	DecisionTagged Decision = "tagged"
	// DecisionPlanned means the changes were computed but not applied
	// (dry-run mode).
	DecisionPlanned Decision = "planned"
	// DecisionCompliant means the resource already carried all desired tags.
	DecisionCompliant Decision = "compliant"
	// DecisionSkippedASG means the event described Auto Scaling (or similar)
	// managed instances, which the pipeline must not touch.
	DecisionSkippedASG Decision = "skipped-asg-managed"
	// DecisionSkippedUnmapped means the source account has no environment
	// mapping configured.
	DecisionSkippedUnmapped Decision = "skipped-unmapped-account"
	// DecisionSkippedDuplicate means the event was already seen (dedupe).
	DecisionSkippedDuplicate Decision = "skipped-duplicate"
	// DecisionSkippedUnsupported means the CloudTrail event type is not one
	// the pipeline enforces tags on.
	DecisionSkippedUnsupported Decision = "skipped-unsupported-event"
	// DecisionSkippedAPIError means the CloudTrail event itself reports a
	// failed API call (errorCode set), so no resource was created.
	DecisionSkippedAPIError Decision = "skipped-api-error"
	// DecisionSkippedNoResources means the event produced no taggable
	// resources.
	DecisionSkippedNoResources Decision = "skipped-no-resources"
	// DecisionRejectedMalformed means the message could not be parsed; it is
	// acknowledged (not retried) because retrying cannot fix it.
	DecisionRejectedMalformed Decision = "rejected-malformed"
	// DecisionResourceMissing means the resource no longer exists (e.g. an
	// instance terminated before tagging ran). Permanent: acknowledge.
	DecisionResourceMissing Decision = "resource-missing"
	// DecisionFailed means processing failed; Retryable indicates whether the
	// message should be reported as a batch item failure for redelivery.
	DecisionFailed Decision = "failed"
	// DecisionAborted means the batch was cancelled before the message could
	// be processed; it is always retryable.
	DecisionAborted Decision = "aborted"
)

// ResourceType identifies the kind of AWS resource created by the event.
type ResourceType string

const (
	ResourceInstance   ResourceType = "instance"
	ResourceVolume     ResourceType = "volume"
	ResourceDBInstance ResourceType = "db-instance"
)

// Caller is the normalized CloudTrail caller identity.
type Caller struct {
	// Type is the CloudTrail userIdentity type: IAMUser, AssumedRole, Root, ...
	Type string
	// PrincipalARN is userIdentity.arn.
	PrincipalARN string
	// SessionIssuerARN is userIdentity.sessionContext.sessionIssuer.arn: the
	// real principal behind an assumed role, when CloudTrail records it.
	SessionIssuerARN string
	// AccountID is the account parsed from PrincipalARN.
	AccountID string
	// AccessKeyID is userIdentity.accessKeyId.
	AccessKeyID string
}

// Resource is a single AWS resource created by the event.
type Resource struct {
	Type ResourceType
	// ID is i-..., vol-... or the RDS DB instance identifier.
	ID string
	// ARN is the fully qualified resource ARN (populated for RDS; EC2 tagging
	// APIs address resources by ID).
	ARN string
	// Tags are the tags observed on the resource at creation time (from the
	// event's request/response elements).
	Tags map[string]string
}

// Event is a normalized CloudTrail "API call" event relevant to tagging.
type Event struct {
	// EnvelopeID is the EventBridge delivery id; the primary dedupe key.
	EnvelopeID string
	// EventID is the CloudTrail eventID; fallback dedupe key.
	EventID     string
	EventName   string
	EventSource string
	EventTime   time.Time
	// Region is the event's awsRegion (fallback: envelope region).
	Region string
	// SourceAccount is the resolved account that owns the created resources.
	SourceAccount string
	// RecipientAccount is CloudTrail's recipientAccountId, kept for auditing.
	RecipientAccount string
	Caller           Caller
	Resources        []Resource
	// RequestTags are the tags supplied with the create request (merged across
	// tag specifications relevant to the event's resources).
	RequestTags map[string]string
	// ErrorCode is non-empty when the CloudTrail event reports a failed API
	// call.
	ErrorCode string
}

// Conflict records an existing tag whose value disagrees with the value the
// pipeline wants to enforce.
type Conflict struct {
	ResourceID string
	Tag        string
	Existing   string
	Desired    string
	// Resolution is "preserved" or "overwritten".
	Resolution string
}

// Violation records a policy problem that cannot be fixed by tagging (e.g. an
// unmapped account or a missing required tag with no configured default).
type Violation struct {
	Code    string
	Message string
}

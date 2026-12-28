// Package tagging defines the service clients the processor needs and the
// pure tag-computation logic. Keeping the AWS SDK adapters in a separate
// package (internal/awsclients) lets these decisions be tested offline with
// fakes.
package tagging

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Tag is a key/value pair.
type Tag struct {
	Key   string
	Value string
}

// NotFoundError is returned by a Describe call when the resource does not
// exist (deleted, or not yet visible). The processor treats it as a
// terminal skip, not a retryable failure.
type NotFoundError struct {
	ResourceID string
	Err        error
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("resource %s not found: %v", e.ResourceID, e.Err)
}
func (e *NotFoundError) Unwrap() error { return e.Err }
func IsNotFound(err error) bool {
	var nf *NotFoundError
	return errors.As(err, &nf)
}

// ThrottleError marks AWS throttling / transient service errors. The
// processor turns these into batch-item failures so SQS redelivers.
type ThrottleError struct {
	Err error
}

func (e *ThrottleError) Error() string { return fmt.Sprintf("throttled: %v", e.Err) }
func (e *ThrottleError) Unwrap() error { return e.Err }

// IsThrottling reports whether err (or anything it wraps) is a throttling
// or transient-service error, by AWS error-code name. SDK adapters should
// wrap such errors in ThrottleError; the string check is a fallback for
// errors that arrive without that wrapping.
func IsThrottling(err error) bool {
	var te *ThrottleError
	if errors.As(err, &te) {
		return true
	}
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, code := range []string{
		"Throttling", "ThrottlingException", "RequestLimitExceeded",
		"TooManyRequestsException", "ServiceUnavailable",
		"RequestThrottled", "PriorRequestNotComplete",
	} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

// EC2Client describes and tags EC2 instances and EBS volumes. Tagging is
// one call per resource type; Describe returns the current tags so the
// processor can preserve existing values.
type EC2Client interface {
	// DescribeInstances returns tags per instance ID. IDs that do not
	// exist should be reported via a *NotFoundError for that ID, not by
	// failing the whole call, so other IDs in the batch still proceed.
	// ASG-managed instances are identified by the
	// "aws:autoscaling:groupName" tag.
	DescribeInstances(ctx context.Context, instanceIDs []string) (map[string]map[string]string, error)
	CreateInstanceTags(ctx context.Context, instanceIDs []string, tags []Tag) error
	// DescribeVolumes returns tags per volume ID.
	DescribeVolumes(ctx context.Context, volumeIDs []string) (map[string]map[string]string, error)
	CreateVolumeTags(ctx context.Context, volumeIDs []string, tags []Tag) error
}

// RDSClient describes and tags RDS DB instances. RDS tags are applied by
// resource ARN, so Describe resolves the identifier to an ARN.
type RDSClient interface {
	// DescribeDBInstances returns, per identifier, the resource ARN and
	// current tags.
	DescribeDBInstances(ctx context.Context, identifiers []string) (map[string]RDSResource, error)
	AddTagsToResource(ctx context.Context, resourceARN string, tags []Tag) error
}

// RDSResource is one described DB instance.
type RDSResource struct {
	ARN  string
	Tags map[string]string
}

// Factory builds service clients for a source account/region. Cross-account
// calls must go through an allowlisted AssumeRole; implementations must
// refuse accounts with no allowlisted role.
type Factory interface {
	EC2For(ctx context.Context, accountID, region string) (EC2Client, error)
	RDSFor(ctx context.Context, accountID, region string) (RDSClient, error)
}

// DesiredTags computes the tags to apply, given the existing tags and the
// enforced values.
//
// Rules (documented in README):
//   - environment is enforced from the account mapping. If the resource
//     already carries an environment tag with a different value, that is a
//     conflict: the existing value is preserved, the conflict is reported
//     via the returned conflict string, and the environment tag is not
//     overwritten.
//   - managedby and createdby are set only when absent or empty; existing
//     non-empty values are preserved.
//   - Only tags that would actually change are returned, so a fully tagged
//     resource produces an empty slice (and no tagging API call).
func DesiredTags(existing map[string]string, environment, managedBy, createdBy string) (apply []Tag, conflict string) {
	if existing == nil {
		existing = map[string]string{}
	}
	if v, ok := existing["environment"]; ok && v != "" && v != environment {
		conflict = fmt.Sprintf("environment conflict: existing %q, enforced %q", v, environment)
	} else if !has(existing, "environment") {
		apply = append(apply, Tag{Key: "environment", Value: environment})
	}
	if !has(existing, "managedby") {
		apply = append(apply, Tag{Key: "managedby", Value: managedBy})
	}
	if !has(existing, "createdby") {
		apply = append(apply, Tag{Key: "createdby", Value: createdBy})
	}
	return apply, conflict
}

func has(existing map[string]string, key string) bool {
	v, ok := existing[key]
	return ok && v != ""
}

// IsAutoscalingManaged reports whether an EC2 instance is managed by Auto
// Scaling (it carries the aws:autoscaling:groupName tag). Such instances
// are skipped: ASG launch templates own their tagging.
func IsAutoscalingManaged(tags map[string]string) bool {
	v, ok := tags["aws:autoscaling:groupName"]
	return ok && v != ""
}

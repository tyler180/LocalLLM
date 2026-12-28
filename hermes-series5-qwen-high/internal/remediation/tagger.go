// Package remediation applies (and reads) tags on AWS resources. All AWS
// access goes through narrow interfaces so the pipeline logic is fully
// testable offline; the concrete implementation uses AWS SDK Go v2.
package remediation

import (
	"context"
	"errors"

	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tags"
)

// Error classes returned by Tagger implementations. The pipeline branches on
// these with errors.Is to decide retry vs. acknowledge semantics.
var (
	// ErrNotFound means the resource does not exist (deleted between the
	// CloudTrail event and tagging). Permanent: retrying will not help.
	ErrNotFound = errors.New("resource not found")

	// ErrThrottled means the AWS API rate-limited us. Retryable: the
	// message should return to the queue and be redriven after the
	// visibility timeout.
	ErrThrottled = errors.New("aws api throttled")

	// ErrAccessDenied means credentials or the assumed role lack
	// permission. Permanent for this configuration; retrying only burns
	// redrive attempts until the DLQ.
	ErrAccessDenied = errors.New("aws api access denied")
)

// ResourceRef identifies one resource to tag.
type ResourceRef struct {
	Type    events.ResourceType
	ID      string
	ARN     string
	Region  string
	Account string
}

// Tagger reads and applies tags. Implementations must be safe for
// concurrent use.
type Tagger interface {
	// GetTags returns the resource's current tags, or a wrapped
	// ErrNotFound / ErrThrottled / ErrAccessDenied.
	GetTags(ctx context.Context, ref ResourceRef) ([]tags.Tag, error)
	// ApplyTags adds tags to the resource. CreateTags semantics: keys
	// already present on the resource are not touched by this pipeline
	// (callers only pass missing keys).
	ApplyTags(ctx context.Context, ref ResourceRef, add []tags.Tag) error
}

// TagType is a small alias kept here to avoid an import cycle in tests; the
// canonical type lives in the tags package.
type Tag = tags.Tag

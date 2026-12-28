// Package tagger abstracts reading and writing resource tags across EC2 and
// RDS, with an AWS SDK v2 implementation that assumes allowlisted
// cross-account roles through STS.
package tagger

import (
	"context"
	"fmt"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

// Tagger reads and writes tags for one resource kind in one region.
//
// GetTags returns the current tags as a key/value map. A missing resource is
// reported as *errs.NotFoundError so callers can distinguish "gone" from
// "throttled". AddTags applies the given tags without removing existing ones
// (CreateTags / AddTagsToResource are merge-semantics on AWS).
type Tagger interface {
	GetTags(ctx context.Context, kind events.ResourceKind, id string) (map[string]string, error)
	AddTags(ctx context.Context, kind events.ResourceKind, id string, tags map[string]string) error
}

// Factory builds Tagger instances for (account, region) pairs, assuming
// cross-account roles where required. Implementations must cache sessions.
type Factory interface {
	Tagger(ctx context.Context, account, region string) (Tagger, error)
}

// resourceARN builds the ARN needed by RDS APIs; EC2 APIs work with bare IDs.
func resourceARN(kind events.ResourceKind, account, region, id string) string {
	switch kind {
	case events.KindDBInstance:
		return fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, id)
	default:
		return id
	}
}

// ARNFor exposes ARN construction for callers that need it (tests, logging).
func ARNFor(kind events.ResourceKind, account, region, id string) string {
	return resourceARN(kind, account, region, id)
}

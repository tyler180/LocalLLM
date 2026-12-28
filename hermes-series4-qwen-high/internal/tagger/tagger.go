// Package tagger reads and writes resource tags through the AWS APIs.
//
// Implementations assume an allowlisted cross-account role in the resource's
// account (or use the pipeline's own credentials for its home account) and
// wrap every SDK call in the shared retry policy for transient failures.
package tagger

import (
	"context"
	"errors"

	"github.com/example/tag-compliance-pipeline/internal/model"
)

// ErrNotFound is returned by Client methods when the resource no longer
// exists (e.g. an instance terminated or a volume deleted before tagging
// ran). It is permanent: the pipeline acknowledges the message instead of
// redelivering it.
var ErrNotFound = errors.New("resource not found")

// Client performs tag reads and writes against one account and region.
type Client interface {
	// CurrentTags returns the tags currently present on the resource.
	CurrentTags(ctx context.Context, res model.Resource) (map[string]string, error)
	// ApplyTags creates or updates the given tags on the resource.
	ApplyTags(ctx context.Context, res model.Resource, tags map[string]string) error
}

// Factory returns a tag Client for an account/region pair. For accounts
// other than the pipeline's own account it assumes the configured
// cross-account role, which must appear in the configured role allowlist.
type Factory interface {
	Client(ctx context.Context, account, region string) (Client, error)
}

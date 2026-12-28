package tagging

import "context"

// Kind identifies the resource family.
type Kind string

const (
	KindEC2    Kind = "ec2"
	KindVolume Kind = "ebs-volume"
	KindRDS    Kind = "rds-db-instance"
)

// Target is one resource to tag, resolved from a CloudTrail event.
type Target struct {
	Kind       Kind
	ResourceID string // instance id, volume id, or dbInstanceIdentifier
	AccountID  string
	Region     string
}

// Tagger reads and writes tags for resources in one account/region.
// GetTags returns (tags, exists, err). exists=false means the resource is gone.
type Tagger interface {
	GetTags(ctx context.Context, t Target) (map[string]string, bool, error)
	SetTags(ctx context.Context, t Target, tags map[string]string) error
}

// Factory builds a Tagger for a source account/region. In production it
// assumes an allowlisted cross-account role when the account differs.
type Factory func(accountID, region string) (Tagger, error)

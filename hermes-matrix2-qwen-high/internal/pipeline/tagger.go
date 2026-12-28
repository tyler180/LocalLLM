package pipeline

import (
	"context"
	"errors"
	"sort"
)

// Well-known tag keys used by the policy.
const (
	// ASGTagKey marks instances managed by an Auto Scaling group; those are
	// skipped because the ASG owns their lifecycle and tagging.
	ASGTagKey = "aws:autoscaling:groupName"
	// EnvironmentTagKey is the environment tag enforced from the
	// account-to-environment mapping.
	EnvironmentTagKey = "environment"
	// CreatedByTagKey records the caller that created the resource.
	CreatedByTagKey = "createdby"
	// ManagedByTagKey records the owning team or system.
	ManagedByTagKey = "managedby"
)

// Tag is a single tag key/value pair.
type Tag struct {
	Key   string
	Value string
}

// ResourceInfo is a resource as seen by the tagger backends.
type ResourceInfo struct {
	ID   string
	Tags []Tag
}

// ErrResourceNotFound is the sentinel returned when a resource no longer
// exists (e.g. it was terminated between event delivery and processing).
var ErrResourceNotFound = errors.New("resource not found")

// EC2Tagger is the EC2-facing slice of the AWS API used by the pipeline. It
// is an interface so tests can run fully offline with fakes.
type EC2Tagger interface {
	// DescribeInstances returns info for the given instance IDs and the IDs
	// that no longer exist.
	DescribeInstances(ctx context.Context, ids []string) ([]ResourceInfo, []string, error)
	// DescribeVolumes returns info for the given volume IDs and the IDs that
	// no longer exist.
	DescribeVolumes(ctx context.Context, ids []string) ([]ResourceInfo, []string, error)
	// AddEC2Tags adds tags to one EC2 resource (instance or volume).
	AddEC2Tags(ctx context.Context, resourceID string, tags []Tag) error
}

// RDSTagger is the RDS-facing slice of the AWS API used by the pipeline.
type RDSTagger interface {
	// DescribeDBInstances returns info for the given identifiers and the
	// identifiers that no longer exist.
	DescribeDBInstances(ctx context.Context, ids []string) ([]ResourceInfo, []string, error)
	// AddRDSTags adds tags to one DB instance.
	AddRDSTags(ctx context.Context, instanceID string, tags []Tag) error
}

// ClientFactory resolves tagging clients for a target account and region.
// Implementations decide between direct credentials (same account) and
// assuming an allowlisted cross-account role.
type ClientFactory interface {
	EC2(ctx context.Context, accountID, region string) (EC2Tagger, error)
	RDS(ctx context.Context, accountID, region string) (RDSTagger, error)
}

// Conflict records a required tag that already exists with a different value.
// Conflicts are reported but never overwritten: existing valid tags are
// preserved.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// MergeTags computes the tagging plan: which desired tags are missing (to
// add) and which conflict with existing values (to report). Existing tags
// that match the desired value are kept as-is; unrelated existing tags are
// never touched. Iteration is deterministic (sorted keys).
func MergeTags(desired map[string]string, existing []Tag) (add []Tag, conflicts []Conflict) {
	byKey := make(map[string]string, len(existing))
	for _, t := range existing {
		if _, dup := byKey[t.Key]; !dup {
			byKey[t.Key] = t.Value
		}
	}

	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := desired[k]
		if ex, ok := byKey[k]; ok {
			if ex == v {
				continue // already compliant, preserve
			}
			conflicts = append(conflicts, Conflict{Key: k, Existing: ex, Desired: v})
			continue
		}
		add = append(add, Tag{Key: k, Value: v})
	}
	return add, conflicts
}

// IsASGManaged reports whether a resource carries the Auto Scaling group tag.
func IsASGManaged(tags []Tag) bool {
	for _, t := range tags {
		if t.Key == ASGTagKey {
			return true
		}
	}
	return false
}

// tagPairs renders tags as "key=value" strings for structured logging.
func tagPairs(tags []Tag) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		out = append(out, t.Key+"="+t.Value)
	}
	return out
}

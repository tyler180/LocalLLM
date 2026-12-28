// Package tagger computes the desired tag set for created resources and
// applies it, preserving existing valid tags and reporting conflicts.
package tagger

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"tagpipeline/internal/events"
)

// Tag is a key/value pair as returned by AWS APIs.
type Tag struct {
	Key   string
	Value string
}

// Plan is the computed outcome for one resource.
type Plan struct {
	ResourceID string

	// Desired are the tags to add (key absent or equal value).
	Desired []Tag
	// Existing are tags already present on the resource that we keep.
	Existing []Tag
	// Conflicts are keys where the resource carries a value that disagrees
	// with the value we would enforce. Conflicts are reported, never
	// overwritten.
	Conflicts []Conflict
	// MissingRequired lists required keys we could not satisfy because the
	// event did not provide a value and no default exists.
	MissingRequired []string
	// Skipped is non-empty when the resource must not be tagged.
	SkipReason string
}

// Conflict records an existing tag that disagrees with the enforced value.
type Conflict struct {
	Key           string
	ExistingValue string
	DesiredValue  string
}

// Compliant reports whether the resource satisfies all required tags after
// the plan is applied (existing + desired), ignoring conflicts which are
// surfaced separately for operators.
func (p Plan) Compliant() bool {
	if p.SkipReason != "" {
		return false
	}
	have := map[string]string{}
	for _, t := range p.Existing {
		have[t.Key] = t.Value
	}
	for _, t := range p.Desired {
		have[t.Key] = t.Value
	}
	for _, key := range RequiredKeys {
		if _, ok := have[key]; !ok {
			return false
		}
	}
	return true
}

// RequiredKeys are enforced on every governed resource.
var RequiredKeys = []string{"managedby", "createdby"}

// PlanInput carries everything needed to compute a plan.
type PlanInput struct {
	ResourceID string

	// AccountEnvironments maps source account -> enforced environment.
	AccountEnvironments map[string]string
	// SourceAccount is the account that owns the resource.
	SourceAccount string
	// Region is where the resource lives.
	Region string

	// CallerCreatedBy is the derived createdby value.
	CallerCreatedBy string

	// CreationTags are tags supplied inline at resource creation.
	CreationTags []events.Tag
	// ExistingTags are the tags currently on the resource (nil when the
	// caller could not read them, e.g. dry-run without describe access).
	ExistingTags []Tag
	// ExistingTagsKnown distinguishes "no tags" from "unknown tags".
	ExistingTagsKnown bool

	// DefaultEnvironment is applied when the account is unmapped and the
	// creation tags do not carry an environment. Empty means do not guess.
	DefaultEnvironment string

	// RequiredTags to enforce.
	RequiredTags []string
}

// Build computes the desired tag set for a resource.
func Build(in PlanInput) Plan {
	plan := Plan{ResourceID: in.ResourceID}

	// Start from creation tags (lowest precedence), then layer enforced
	// values on top. Existing tags always win: we never overwrite.
	desired := map[string]string{}
	for _, t := range in.CreationTags {
		desired[strings.ToLower(t.Key)] = t.Value
	}

	// environment: enforced from account mapping, else creation tag.
	env, mapped := in.AccountEnvironments[in.SourceAccount]
	if mapped && env != "" {
		desired["environment"] = env
	} else if in.DefaultEnvironment != "" && desired["environment"] == "" {
		desired["environment"] = in.DefaultEnvironment
	}

	// createdby: derived from the caller; creation tag wins only if we
	// could not derive one.
	if in.CallerCreatedBy != "" && in.CallerCreatedBy != "unknown" {
		desired["createdby"] = in.CallerCreatedBy
	}

	required := in.RequiredTags
	if len(required) == 0 {
		required = RequiredKeys
	}

	// Partition against existing tags.
	existing := map[string]string{}
	for _, t := range in.ExistingTags {
		existing[strings.ToLower(t.Key)] = t.Value
		plan.Existing = append(plan.Existing, t)
	}

	for _, key := range sortedKeys(desired) {
		want := desired[key]
		if have, ok := existing[key]; ok {
			if have == want {
				// Already compliant; nothing to do but record as existing.
				continue
			}
			// Conflict: preserve existing value, report the disagreement.
			plan.Conflicts = append(plan.Conflicts, Conflict{
				Key:           key,
				ExistingValue: have,
				DesiredValue:  want,
			})
			continue
		}
		plan.Desired = append(plan.Desired, Tag{Key: key, Value: want})
	}

	// Determine missing required keys after applying desired+existing.
	have := map[string]string{}
	for k, v := range existing {
		have[k] = v
	}
	for _, t := range plan.Desired {
		have[strings.ToLower(t.Key)] = t.Value
	}
	for _, key := range required {
		key = strings.ToLower(key)
		if _, ok := have[key]; !ok {
			plan.MissingRequired = append(plan.MissingRequired, key)
		}
	}

	return plan
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ApplyResult summarizes what an applier did for one resource.
type ApplyResult struct {
	ResourceID string
	TagsAdded  []Tag
	Conflicts  []Conflict
	Skipped    bool
	SkipReason string
	DryRun     bool
	Compliant  bool
	MissingReq []string
}

// Applier applies tag plans to real resources. Implementations must
// honor ctx cancellation and return *ErrResourceNotFound when the
// resource no longer exists.
type Applier interface {
	Apply(ctx context.Context, plan Plan, region, account string) (ApplyResult, error)
}

// ErrResourceNotFound signals the resource no longer exists. Callers treat
// this as terminal (no retry): the resource is gone, tagging is moot.
type ErrResourceNotFound struct {
	ResourceID string
	Service    string
}

func (e *ErrResourceNotFound) Error() string {
	return fmt.Sprintf("%s resource %s not found", e.Service, e.ResourceID)
}

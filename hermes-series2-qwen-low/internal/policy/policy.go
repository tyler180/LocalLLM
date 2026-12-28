// Package policy implements the tag compliance rules: which tags are
// required, how the desired values are derived, and how desired tags merge
// with tags that already exist on the resource.
package policy

import (
	"fmt"
	"sort"
	"strings"
)

// Required tag keys enforced on every managed resource.
const (
	KeyEnvironment = "environment"
	KeyManagedBy   = "managedby"
	KeyCreatedBy   = "createdby"
)

// Policy is the configured tagging policy.
type Policy struct {
	// AccountEnvMap maps account IDs to the enforced environment value.
	AccountEnvMap map[string]string
	// ManagedBy is the enforced managedby value.
	ManagedBy string
}

// DesiredTags computes the tags that must be present on a resource created
// in accountID by caller. It fails when the account has no mapped
// environment: the pipeline never guesses an environment.
func (p *Policy) DesiredTags(accountID, caller string) (map[string]string, error) {
	env, ok := p.AccountEnvMap[accountID]
	if !ok || strings.TrimSpace(env) == "" {
		return nil, fmt.Errorf("account %s has no mapped environment", accountID)
	}
	if strings.TrimSpace(p.ManagedBy) == "" {
		return nil, fmt.Errorf("managedby value is not configured")
	}
	return map[string]string{
		KeyEnvironment: env,
		KeyManagedBy:   p.ManagedBy,
		KeyCreatedBy:   caller,
	}, nil
}

// Conflict records a required tag whose existing value differs from the
// desired value. Existing values are preserved; conflicts are only reported.
type Conflict struct {
	ResourceID string
	Key        string
	Existing   string
	Desired    string
}

// Plan is the outcome of merging desired tags with existing tags for one
// resource.
type Plan struct {
	ResourceID string
	// Add contains tags to create (keys missing on the resource).
	Add map[string]string
	// Preserve contains existing valid tags that are kept untouched.
	Preserve map[string]string
	// Conflicts lists required tags whose existing value differs.
	Conflicts []Conflict
}

// NeedsWrite reports whether any tag must be added.
func (pl Plan) NeedsWrite() bool { return len(pl.Add) > 0 }

// Merge combines existing tags on a resource with the desired policy tags.
//
// Rules:
//   - Existing tags not covered by the policy are always preserved.
//   - A required tag that already matches the desired value is preserved
//     and not rewritten.
//   - A required tag with a different existing value is a conflict: the
//     existing value is preserved and the conflict is reported; the pipeline
//     never overwrites a tag it did not create.
//   - A missing required tag is added.
func Merge(resourceID string, existing, desired map[string]string) Plan {
	plan := Plan{
		ResourceID: resourceID,
		Add:        map[string]string{},
		Preserve:   map[string]string{},
	}
	for k, v := range existing {
		plan.Preserve[k] = v
	}
	for _, k := range sortedKeys(desired) {
		want := desired[k]
		have, ok := existing[k]
		if !ok {
			plan.Add[k] = want
			continue
		}
		if have == want {
			continue // already compliant; Preserve already holds it
		}
		plan.Conflicts = append(plan.Conflicts, Conflict{
			ResourceID: resourceID,
			Key:        k,
			Existing:   have,
			Desired:    want,
		})
	}
	return plan
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

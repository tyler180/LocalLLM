// Package policy implements the tag compliance rules: required tags,
// environment enforcement from account mappings, conflict detection,
// preservation of existing valid tags, and ASG-managed instance skipping.
package policy

import (
	"fmt"
	"strings"
)

// Plan is the outcome of evaluating one event against the tag policy.
type Plan struct {
	// Desired tags to apply (missing keys only; existing valid tags are
	// preserved and never overwritten).
	Add map[string]string
	// Conflicts: tag keys where the resource already carries a valid but
	// different value. Reported, never overwritten.
	Conflicts []Conflict
	// Violations: required tags that could not be satisfied (no value
	// derivable). Makes the item permanently non-compliant.
	Violations []string
	// Skipped is set when the item must not be tagged at all (e.g. ASG
	// managed), with a human-readable reason.
	Skipped    bool
	SkipReason string
}

// Conflict records an existing tag that disagrees with policy.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// Input is everything the policy needs about one event/resource.
type Input struct {
	// ExistingTags are tags already present on the resource (from the
	// create request's tagSpecifications, or a prior read).
	ExistingTags map[string]string
	// Caller-derived createdby value.
	CreatedBy string
	// Environment derived from the account -> environment mapping.
	Environment string
	// ASGManaged is true when the resource is managed by Auto Scaling.
	ASGManaged bool
	// RequiredTagKeys from configuration.
	RequiredTagKeys []string
}

// Evaluate applies the tag policy and returns a plan.
//
// Rules:
//  1. ASG-managed resources are skipped (autoscaling owns their lifecycle
//     tags; re-tagging fights the scaling process).
//  2. environment comes from the account mapping; if the account is not
//     mapped, the item is skipped (cannot enforce what is not configured).
//  3. managedby is required: taken from existing tags if valid, otherwise
//     it is a violation (we never invent an owner).
//  4. createdby is derived from the caller identity (including assumed-role
//     session chains); it is required and always derivable from a well-formed
//     CloudTrail event.
//  5. Existing valid tags are preserved. A tag whose value disagrees with
//     policy is reported as a conflict, not overwritten.
func Evaluate(in Input) Plan {
	plan := Plan{Add: map[string]string{}}

	if in.ASGManaged {
		plan.Skipped = true
		plan.SkipReason = "auto-scaling managed instance"
		return plan
	}
	if in.Environment == "" {
		plan.Skipped = true
		plan.SkipReason = "account not mapped to an environment"
		return plan
	}

	desired := map[string]string{
		"environment": in.Environment,
	}
	if in.CreatedBy != "" {
		desired["createdby"] = in.CreatedBy
	}

	// Add every derivable desired tag that is missing. Existing tags with a
	// different value are conflicts: reported, never overwritten.
	for key, want := range desired {
		if existing, present := in.ExistingTags[key]; present {
			if existing != want {
				plan.Conflicts = append(plan.Conflicts, Conflict{
					Key: key, Existing: existing, Desired: want,
				})
			}
			continue // already compliant or conflicting-but-preserved
		}
		plan.Add[key] = want
	}

	// Required keys with no derivable value must already be present; we
	// never fabricate an owner, so a missing managedby is a violation.
	for _, key := range in.RequiredTagKeys {
		if _, derivable := desired[key]; derivable {
			continue
		}
		if _, present := in.ExistingTags[key]; !present {
			plan.Violations = append(plan.Violations, fmt.Sprintf(
				"required tag %q missing and not derivable from the event", key))
		}
	}
	if hasKey(in.RequiredTagKeys, "createdby") && in.CreatedBy == "" {
		plan.Violations = append(plan.Violations,
			"required tag 'createdby' could not be derived from caller identity")
	}

	return plan
}

// HasViolations reports whether the plan is permanently non-compliant.
func (p Plan) HasViolations() bool { return len(p.Violations) > 0 }

// Describe renders a plan for logs.
func (p Plan) Describe() string {
	parts := make([]string, 0, 4)
	for k, v := range p.Add {
		parts = append(parts, fmt.Sprintf("add %s=%s", k, v))
	}
	for _, c := range p.Conflicts {
		parts = append(parts, fmt.Sprintf("conflict %s: existing=%q desired=%q", c.Key, c.Existing, c.Desired))
	}
	parts = append(parts, p.Violations...)
	return strings.Join(parts, "; ")
}

func hasKey(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// Package tagging holds the pure tag-planning decision: given the tags
// already on a resource and the desired compliance tags, decide which to
// apply, which existing values to preserve, and which differences are
// conflicts. Keeping this pure makes the preservation/conflict rules
// testable without any AWS client.
package tagging

import "example.com/tag-compliance/internal/eventparse"

// Tag keys enforced by this pipeline.
const (
	KeyEnvironment = "environment"
	KeyManagedBy   = "managedby"
	KeyCreatedBy   = "createdby"
)

// Plan is the outcome of comparing existing and desired tags.
type Plan struct {
	Apply     map[string]string // tags to write (only missing/invalid keys)
	Preserved map[string]string // existing valid values kept, even if != desired
	Conflicts map[string]Conflict
	ASG       bool // resource is Auto Scaling managed: skip entirely
}

// Conflict records an existing valid value that differs from desired.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// DesiredTags builds the compliance tags for an event. Environment comes
// from the account mapping, managedby from configuration, createdby from
// the CloudTrail caller.
func DesiredTags(env, managedBy, caller string) map[string]string {
	return map[string]string{
		KeyEnvironment: env,
		KeyManagedBy:   managedBy,
		KeyCreatedBy:   caller,
	}
}

// validValue reports whether an existing value counts as "valid" for its
// key: non-empty, and for environment one of dev/qa/prod.
func validValue(key, value string) bool {
	if value == "" {
		return false
	}
	if key == KeyEnvironment {
		return value == "dev" || value == "qa" || value == "prod"
	}
	return true
}

// PlanTags computes the plan. Preservation rule: a non-empty, valid
// existing value is never overwritten. If it differs from the desired
// value it is recorded as a conflict (reported, not "fixed"). Invalid or
// missing values are (re)written. ASG-managed EC2 instances (identified
// by the aws:autoscaling:groupName tag) are skipped before any plan is
// computed.
func PlanTags(resourceType eventparse.ResourceType, existing, desired map[string]string) Plan {
	plan := Plan{Apply: map[string]string{}, Preserved: map[string]string{}, Conflicts: map[string]Conflict{}}
	if resourceType == eventparse.ResourceInstance {
		if v, ok := existing["aws:autoscaling:groupName"]; ok && v != "" {
			plan.ASG = true
			return plan
		}
	}
	for key, want := range desired {
		got, present := existing[key]
		if present && validValue(key, got) {
			plan.Preserved[key] = got
			if got != want {
				plan.Conflicts[key] = Conflict{Key: key, Existing: got, Desired: want}
			}
			continue
		}
		plan.Apply[key] = want
	}
	return plan
}

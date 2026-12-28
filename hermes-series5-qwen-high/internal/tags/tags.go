// Package tags implements the tag compliance decision logic: what tags a
// resource must carry, what already satisfies that, and what to do when an
// existing tag conflicts with policy. The pipeline never overwrites an
// existing tag value; conflicts are reported instead.
package tags

import (
	"fmt"
	"sort"
	"strings"
)

// Tag is a single key/value pair.
type Tag struct {
	Key   string
	Value string
}

// KV returns "key=value" for logs.
func (t Tag) KV() string { return t.Key + "=" + t.Value }

// Action is the outcome of planning tags for one resource.
type Action string

const (
	ActionApply         Action = "apply"            // add missing tags via API
	ActionDryRun        Action = "dry_run"          // would apply; disabled by default config
	ActionSkipCompliant Action = "skip_compliant"   // all required tags present and correct
	ActionSkipConflict  Action = "skip_conflict"    // existing tag disagrees; reported, not overwritten
	ActionSkipASG       Action = "skip_asg_managed" // Auto Scaling group owns the lifecycle
)

// Conflict describes an existing tag whose value disagrees with policy.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

func (c Conflict) String() string {
	return fmt.Sprintf("%s: existing=%q desired=%q", c.Key, c.Existing, c.Desired)
}

// Plan is the result of evaluating one resource against policy.
type Plan struct {
	Action    Action
	Add       []Tag      // tags to create (only keys missing on the resource)
	Conflicts []Conflict // existing tags that disagree with policy
	Reason    string
}

// IsASGManaged reports whether existing tags show the resource is managed by
// an Auto Scaling group. ASG-owned resources are skipped: the group's launch
// configuration/template owns their lifecycle and tags.
func IsASGManaged(existing []Tag) bool {
	for _, t := range existing {
		if t.Key == "aws:autoscaling:groupName" || strings.HasPrefix(t.Key, "aws:autoscaling:") {
			return true
		}
	}
	return false
}

// PlanOptions drives Plan evaluation.
type PlanOptions struct {
	// Desired holds the policy-required tags: managedby (from config
	// default), createdby (derived from the CloudTrail caller), and
	// environment (from the account mapping) when required.
	Desired map[string]string
	// Required lists the tag keys enforced by policy.
	Required []string
	// Existing are the tags currently on the resource.
	Existing []Tag
	// ASGManaged short-circuits to ActionSkipASG when true.
	ASGManaged bool
	// DryRun converts a would-be apply into ActionDryRun.
	DryRun bool
}

// Evaluate computes the tagging action for one resource.
//
// Rules:
//  1. ASG-managed resources are skipped entirely.
//  2. Existing tags are preserved; the pipeline only ever adds missing keys.
//  3. A required tag present with a different value is a conflict: reported
//     and left untouched (never overwritten).
//  4. If every required tag is present and correct, the resource is
//     compliant and no API call is needed (this also makes duplicate
//     deliveries idempotent).
func Evaluate(opts PlanOptions) Plan {
	if opts.ASGManaged {
		return Plan{Action: ActionSkipASG, Reason: "resource managed by Auto Scaling group"}
	}
	existing := map[string]string{}
	for _, t := range opts.Existing {
		existing[t.Key] = t.Value
	}

	var conflicts []Conflict
	var add []Tag
	for _, key := range opts.Required {
		desired, ok := opts.Desired[key]
		if !ok {
			continue
		}
		if cur, present := existing[key]; present {
			if cur != desired {
				conflicts = append(conflicts, Conflict{Key: key, Existing: cur, Desired: desired})
			}
			continue // present: preserved whether compliant or conflicting
		}
		add = append(add, Tag{Key: key, Value: desired})
	}
	sort.Slice(add, func(i, j int) bool { return add[i].Key < add[j].Key })

	switch {
	case len(conflicts) > 0:
		msgs := make([]string, len(conflicts))
		for i, c := range conflicts {
			msgs[i] = c.String()
		}
		return Plan{Action: ActionSkipConflict, Conflicts: conflicts,
			Reason: "existing tag conflicts with policy; not overwritten: " + strings.Join(msgs, "; ")}
	case len(add) == 0:
		return Plan{Action: ActionSkipCompliant, Reason: "all required tags present"}
	case opts.DryRun:
		return Plan{Action: ActionDryRun, Add: add, Reason: "dry-run: would add tags"}
	default:
		return Plan{Action: ActionApply, Add: add, Reason: "adding missing required tags"}
	}
}

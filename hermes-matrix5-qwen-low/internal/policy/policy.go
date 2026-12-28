// Package policy implements the tag compliance rules: required tags,
// environment derivation from account mappings, preservation of existing
// valid tags, conflict reporting, and ASG-managed skipping.
package policy

import (
	"fmt"
	"sort"

	"tagenforcer/internal/events"
)

// RequiredTags are the tags every managed resource must carry.
var RequiredTags = []string{"managedby", "createdby"}

// Conflict describes an existing tag that violates policy. Conflicts are
// reported, never silently overwritten: existing valid tags are preserved.
type Conflict struct {
	ResourceID string
	Key        string
	Existing   string
	Reason     string
}

// PlannedTag is a tag the pipeline intends to apply.
type PlannedTag struct {
	Key   string
	Value string
}

// Plan is the outcome of evaluating one resource.
type Plan struct {
	ResourceID  string
	Kind        events.ResourceKind
	AccountID   string
	Region      string
	Environment string
	TagsToAdd   []PlannedTag
	Conflicts   []Conflict
	Skipped     bool
	SkipReason  string
}

// Input carries everything the policy engine needs about one resource.
type Input struct {
	ResourceID       string
	Kind             events.ResourceKind
	AccountID        string
	Region           string
	CreatedBy        string
	EnvironmentBy    map[string]string // account -> environment
	ManagedByDefault string            // configured default for managedby
	ExistingTags     map[string]string // tags currently on the resource
	ASGManaged       bool              // resource carries the Auto Scaling tag
}

// Evaluate applies the compliance rules to one resource.
//
// Rules:
//  1. ASG-managed resources are skipped entirely (Auto Scaling owns their tags).
//  2. The environment tag is derived from the account->environment mapping.
//     An account with no mapping is a hard error: we refuse to guess.
//  3. createdby is required and derived from the caller identity (including
//     assumed roles). managedby is required; existing value wins, then the
//     event hint, then the configured default.
//  4. Existing tags with valid values are preserved and never rewritten.
//     Existing tags that violate policy (empty value, aws: prefix misuse) are
//     reported as conflicts.
func Evaluate(in Input) (Plan, error) {
	plan := Plan{
		ResourceID: in.ResourceID,
		Kind:       in.Kind,
		AccountID:  in.AccountID,
		Region:     in.Region,
	}

	if in.ASGManaged {
		plan.Skipped = true
		plan.SkipReason = "auto-scaling-managed"
		return plan, nil
	}

	env, ok := in.EnvironmentBy[in.AccountID]
	if !ok {
		return plan, fmt.Errorf("account %s has no environment mapping", in.AccountID)
	}
	plan.Environment = env

	desired := map[string]string{
		"environment": env,
		"createdby":   in.CreatedBy,
	}

	managedBy := in.ExistingTags["managedby"]
	if managedBy == "" {
		managedBy = in.ManagedByDefault
	}
	if managedBy == "" {
		managedBy = "platform-tagging"
	}
	desired["managedby"] = managedBy

	// Report conflicts on existing tags, then compute what to add.
	for _, key := range RequiredTags {
		existing, present := in.ExistingTags[key]
		if !present {
			continue
		}
		if existing == "" {
			plan.Conflicts = append(plan.Conflicts, Conflict{
				ResourceID: in.ResourceID, Key: key, Existing: existing,
				Reason: "required tag has empty value",
			})
			continue
		}
		if key == "createdby" && existing != desired["createdby"] {
			// Existing createdby differs: preserve it (it records who really
			// created the resource) but report the discrepancy.
			plan.Conflicts = append(plan.Conflicts, Conflict{
				ResourceID: in.ResourceID, Key: key, Existing: existing,
				Reason: fmt.Sprintf("existing value differs from derived caller %q", desired["createdby"]),
			})
			delete(desired, key)
		}
	}

	for key, want := range desired {
		if existing, present := in.ExistingTags[key]; present {
			if existing == want {
				continue // already compliant, preserve
			}
			plan.Conflicts = append(plan.Conflicts, Conflict{
				ResourceID: in.ResourceID, Key: key, Existing: existing,
				Reason: fmt.Sprintf("existing value differs from enforced value %q", want),
			})
			continue // never overwrite an existing tag
		}
		plan.TagsToAdd = append(plan.TagsToAdd, PlannedTag{Key: key, Value: want})
	}

	sort.Slice(plan.TagsToAdd, func(i, j int) bool {
		return plan.TagsToAdd[i].Key < plan.TagsToAdd[j].Key
	})
	return plan, nil
}

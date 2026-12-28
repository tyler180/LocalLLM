// Package policy decides which tags must be present on a resource and what
// their values should be, given configuration, the caller identity, and the
// tags requested at creation time.
package policy

import (
	"fmt"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/events"
)

// Conflict describes an existing tag whose value disagrees with the value the
// policy requires. Conflicts are reported, never silently overwritten.
type Conflict struct {
	Key      string
	Existing string
	Wanted   string
}

// Decision is the outcome of evaluating one resource against the policy.
type Decision struct {
	// Apply lists tags to create (missing or to be overwritten in non-conflict cases).
	Apply map[string]string
	// Conflicts lists tags that exist with a different value. These are logged
	// and reported but not modified.
	Conflicts []Conflict
	// Reason explains a no-op decision (e.g. "compliant").
	Reason string
}

// Evaluate computes the required tag set for a resource.
//
// Rules:
//   - environment comes from the configurable account->environment mapping;
//     an account with no mapping is a hard error (fail closed).
//   - createdby is derived from the caller identity, including assumed-role
//     sessions (role/session form).
//   - managedby defaults to the configured value when not requested at
//     creation time.
//   - Any tag requested at creation time is preserved as-is unless it is a
//     required key, in which case the required value wins (and a conflict is
//     recorded when an existing tag disagrees).
func Evaluate(cfg config.Config, ev *events.CreateEvent, existing map[string]string) (Decision, error) {
	if len(ev.Resources) == 0 {
		return Decision{}, fmt.Errorf("no resources in event %s", ev.EventID)
	}
	env, ok := cfg.Environment(ev.AccountID)
	if !ok {
		return Decision{}, fmt.Errorf("account %s has no environment mapping (fail closed)", ev.AccountID)
	}

	wanted := map[string]string{
		"environment": env,
		"createdby":   ev.DerivedCaller(),
	}
	if mb, ok := ev.RequestedBy["managedby"]; ok && mb != "" {
		wanted["managedby"] = mb
	} else {
		wanted["managedby"] = cfg.ManagedByValue
	}

	d := Decision{Apply: map[string]string{}, Conflicts: nil}
	for _, key := range cfg.RequiredTags {
		req, ok := wanted[key]
		if !ok {
			continue // required key not produced by policy for this event
		}
		if cur, exists := existing[key]; exists {
			if cur == req {
				continue // compliant, preserve
			}
			d.Conflicts = append(d.Conflicts, Conflict{Key: key, Existing: cur, Wanted: req})
			continue // never overwrite an existing conflicting value
		}
		d.Apply[key] = req
	}

	// environment is policy-critical: enforce it even when it is not listed in
	// RequiredTags, using the same conflict semantics.
	if cur, exists := existing["environment"]; exists {
		if cur != wanted["environment"] {
			d.Conflicts = append(d.Conflicts, Conflict{Key: "environment", Existing: cur, Wanted: wanted["environment"]})
		}
	} else if _, already := d.Apply["environment"]; !already {
		d.Apply["environment"] = wanted["environment"]
	}

	if len(d.Apply) == 0 && len(d.Conflicts) == 0 {
		d.Reason = "compliant"
	} else if len(d.Apply) == 0 {
		d.Reason = "conflicts-only"
	} else {
		d.Reason = "non-compliant"
	}
	return d, nil
}

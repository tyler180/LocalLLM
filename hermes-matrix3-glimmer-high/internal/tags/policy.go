// Package tags decides which tags to apply. Existing tags are never
// overwritten: if a managed key already exists with a different value a
// conflict is reported and the existing value is preserved.
package tags

import (
	"fmt"
	"sort"
)

// Desired holds the tags this pipeline wants on a newly created resource.
type Desired struct {
	Environment string
	ManagedBy   string
	CreatedBy   string
}

// Values returns the desired tags as a map.
func (d Desired) Values() map[string]string {
	return map[string]string{
		"environment": d.Environment,
		"managedby":   d.ManagedBy,
		"createdby":   d.CreatedBy,
	}
}

// Decision is the outcome of comparing desired tags with existing tags.
type Decision struct {
	ToApply   map[string]string // only missing managed keys
	Conflicts []string          // "key: existing=<x> desired=<y>"
	UpToDate  bool              // all desired tags already present correctly
}

// Decide compares desired tags against the tags already on the resource.
// Non-managed tags are irrelevant here and are left untouched by callers,
// which only ever send Decision.ToApply.
func Decide(desired Desired, existing map[string]string) Decision {
	dec := Decision{ToApply: map[string]string{}}
	for key, want := range desired.Values() {
		got, ok := existing[key]
		if !ok {
			dec.ToApply[key] = want
			continue
		}
		if got != want {
			dec.Conflicts = append(dec.Conflicts, fmt.Sprintf("%s: existing=%q desired=%q", key, got, want))
		}
	}
	sort.Strings(dec.Conflicts)
	dec.UpToDate = len(dec.ToApply) == 0 && len(dec.Conflicts) == 0
	return dec
}

// ValidateDesired enforces the "required" rules before any AWS call.
func ValidateDesired(d Desired) error {
	if d.Environment == "" {
		return fmt.Errorf("environment is required (account not in mapping)")
	}
	switch d.Environment {
	case "dev", "qa", "prod":
	default:
		return fmt.Errorf("environment %q is not one of dev/qa/prod", d.Environment)
	}
	if d.ManagedBy == "" {
		return fmt.Errorf("managedby is required")
	}
	if d.CreatedBy == "" {
		return fmt.Errorf("createdby is required (caller identity not derivable)")
	}
	return nil
}

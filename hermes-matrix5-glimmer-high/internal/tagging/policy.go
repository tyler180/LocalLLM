// Package tagging decides, for a resource's current tags and the
// desired compliance tags, what may be applied. Existing tags are never
// overwritten: a desired key that is present with a different value is
// reported as a conflict and preserved.
package tagging

import "sort"

// DesiredKeys are the tags this pipeline enforces, in canonical order.
var DesiredKeys = []string{"createdby", "environment", "managedby"}

// DesiredTags builds the desired tag set from configuration and the
// caller derived from the CloudTrail event.
func DesiredTags(environment, managedBy, createdBy string) map[string]string {
	return map[string]string{
		"environment": environment,
		"managedby":   managedBy,
		"createdby":   createdBy,
	}
}

// Conflict records a desired tag that already exists with another value.
// The existing value wins; the conflict is surfaced in logs/metrics.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// Decision is the outcome of evaluating existing tags against desired.
type Decision struct {
	// ToApply contains only desired keys that are absent. It is never
	// populated with a key that already exists (valid or conflicting).
	ToApply map[string]string
	// Conflicts contains desired keys present with a different value.
	Conflicts []Conflict
	// AlreadyCompliant is true when every desired key is present with
	// exactly the desired value.
	AlreadyCompliant bool
}

// Evaluate compares existing and desired tags. Keys in existing that are
// not in desired are left untouched and are not reported.
func Evaluate(existing, desired map[string]string) Decision {
	d := Decision{ToApply: map[string]string{}}
	for _, key := range DesiredKeys {
		want, ok := desired[key]
		if !ok {
			continue
		}
		have, present := existing[key]
		switch {
		case !present:
			d.ToApply[key] = want
		case have == want:
			// Compliant for this key.
		default:
			d.Conflicts = append(d.Conflicts, Conflict{Key: key, Existing: have, Desired: want})
		}
	}
	d.AlreadyCompliant = len(d.ToApply) == 0 && len(d.Conflicts) == 0
	return d
}

// SortedKeys returns the keys of m in deterministic order (for stable
// log output and test assertions).
func SortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

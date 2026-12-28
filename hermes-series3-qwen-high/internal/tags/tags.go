// Package tags computes the desired tag set for a resource and diffs it
// against existing tags, preserving valid tags and reporting conflicts.
package tags

import "sort"

// Required tag keys enforced by the pipeline.
const (
	KeyEnvironment = "environment"
	KeyManagedBy   = "managedby"
	KeyCreatedBy   = "createdby"
)

// Tag is a single key/value pair.
type Tag struct {
	Key   string
	Value string
}

// Plan is the outcome of diffing desired tags against existing tags.
type Plan struct {
	// Add contains tags to create (missing keys only; existing keys are never
	// overwritten by the pipeline).
	Add []Tag
	// Preserve contains existing keys that already match the desired value
	// or are valid non-managed tags we leave untouched.
	Preserve []string
	// Conflicts lists existing keys whose value differs from the desired
	// value. Conflicts are reported, never auto-resolved.
	Conflicts []Conflict
}

// Conflict is an existing tag whose value disagrees with the desired value.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// Desired returns the tag set the pipeline enforces for a resource.
func Desired(environment, managedBy, createdBy string) []Tag {
	return []Tag{
		{Key: KeyEnvironment, Value: environment},
		{Key: KeyManagedBy, Value: managedBy},
		{Key: KeyCreatedBy, Value: createdBy},
	}
}

// Diff compares desired tags against existing tags.
//
// Rules:
//   - Existing key with a matching desired value: preserved, nothing to add.
//   - Existing key with a different value: recorded as a Conflict and
//     preserved (the pipeline never overwrites tags it did not create).
//   - Missing key: added.
//   - Existing keys not in the desired set: preserved silently.
func Diff(desired, existing []Tag) Plan {
	existingMap := make(map[string]string, len(existing))
	for _, t := range existing {
		existingMap[t.Key] = t.Value
	}

	plan := Plan{}
	desiredKeys := make(map[string]bool, len(desired))
	for _, d := range desired {
		desiredKeys[d.Key] = true
		if cur, ok := existingMap[d.Key]; ok {
			if cur == d.Value {
				plan.Preserve = append(plan.Preserve, d.Key)
				continue
			}
			plan.Conflicts = append(plan.Conflicts, Conflict{
				Key:      d.Key,
				Existing: cur,
				Desired:  d.Value,
			})
			plan.Preserve = append(plan.Preserve, d.Key)
			continue
		}
		plan.Add = append(plan.Add, d)
	}
	for _, t := range existing {
		if !desiredKeys[t.Key] {
			plan.Preserve = append(plan.Preserve, t.Key)
		}
	}
	sort.Strings(plan.Preserve)
	sort.Slice(plan.Conflicts, func(i, j int) bool { return plan.Conflicts[i].Key < plan.Conflicts[j].Key })
	return plan
}

// HasConflicts reports whether the plan contains conflicts.
func (p Plan) HasConflicts() bool { return len(p.Conflicts) > 0 }

// IsCompliant reports whether no changes are required (all desired tags exist
// with matching values, even if conflicts exist — conflicts are reported but
// do not block compliance of the missing-key sense).
func (p Plan) IsCompliant() bool { return len(p.Add) == 0 && len(p.Conflicts) == 0 }

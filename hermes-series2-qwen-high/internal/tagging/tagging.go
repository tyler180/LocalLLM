// Package tagging computes the diff between desired and existing resource tags.
//
// Policy: existing valid tags are never modified. Missing desired tags are
// added; desired tags that already exist with a different value are reported
// as conflicts and left untouched.
package tagging

// ASGManagedTagKey marks a resource as managed by an Auto Scaling group.
// Such resources are skipped: the ASG (or its launch template) owns their tags.
const ASGManagedTagKey = "aws:autoscaling:groupName"

// Conflict records a desired tag that already exists with a different value.
type Conflict struct {
	ResourceID string `json:"resource_id"`
	Key        string `json:"key"`
	Existing   string `json:"existing"`
	Desired    string `json:"desired"`
}

// Result is the outcome of merging desired tags onto existing tags.
type Result struct {
	ResourceID string
	// Add contains desired keys that are missing on the resource.
	Add map[string]string
	// Conflicts contains desired keys present with a differing value.
	Conflicts []Conflict
	// Compliant contains desired keys already present with the desired value.
	Compliant map[string]string
}

// IsASGManaged reports whether existing tags mark the resource as managed by
// an Auto Scaling group.
func IsASGManaged(existing map[string]string) bool {
	_, ok := existing[ASGManagedTagKey]
	return ok
}

// Plan merges desired onto existing without ever modifying existing tags:
//
//   - missing desired keys go into Add
//   - differing values go into Conflicts (existing value wins, is preserved)
//   - matching keys go into Compliant
//
// Desired keys with an empty value are ignored (never enforced empty).
func Plan(resourceID string, desired, existing map[string]string) Result {
	p := Result{
		ResourceID: resourceID,
		Add:        map[string]string{},
		Compliant:  map[string]string{},
	}
	for key, want := range desired {
		if want == "" {
			continue
		}
		current, exists := existing[key]
		switch {
		case !exists:
			p.Add[key] = want
		case current == want:
			p.Compliant[key] = want
		default:
			p.Conflicts = append(p.Conflicts, Conflict{
				ResourceID: resourceID,
				Key:        key,
				Existing:   current,
				Desired:    want,
			})
		}
	}
	return p
}

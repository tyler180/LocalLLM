package tagger

import "sort"

// Desired returns the tags to enforce. Caller may be empty only if unknown.
func Desired(environment, managedBy, createdBy string) map[string]string {
	m := map[string]string{}
	if environment != "" {
		m["environment"] = environment
	}
	if managedBy != "" {
		m["managedby"] = managedBy
	}
	if createdBy != "" {
		m["createdby"] = createdBy
	}
	return m
}

type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// Plan: preserve existing non-empty tags; only add missing desired tags.
// A conflict is reported when an existing tag has a different non-empty value
// than desired. Conflicting keys are NOT overwritten.
func Plan(existing, desired map[string]string) (toApply map[string]string, conflicts []Conflict) {
	toApply = map[string]string{}
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if ex, ok := existing[k]; ok && ex != "" {
			if ex != desired[k] {
				conflicts = append(conflicts, Conflict{Key: k, Existing: ex, Desired: desired[k]})
			}
			continue
		}
		toApply[k] = desired[k]
	}
	return toApply, conflicts
}

func IsASGTag(tags map[string]string) bool {
	_, ok := tags["aws:autoscaling:group/name"]
	return ok
}

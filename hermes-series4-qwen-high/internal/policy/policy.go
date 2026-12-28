// Package policy computes the tag changes the pipeline wants to enforce on a
// resource: which tags to add, which conflicting values to overwrite (or
// preserve), and which policy violations cannot be fixed by tagging.
//
// The engine is pure logic over maps — no AWS calls — so the full policy
// behavior is unit-testable offline.
package policy

import (
	"fmt"
	"sort"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/identity"
	"github.com/example/tag-compliance-pipeline/internal/model"
)

// RequiredTags are the tag keys the pipeline must ensure exist on every
// resource it manages.
var RequiredTags = []string{"managedby", "createdby"}

// Plan is the computed set of tag changes for a single resource.
type Plan struct {
	// Adds maps tag keys to values that should be created.
	Adds map[string]string
	// Updates maps tag keys to values that replace conflicting existing
	// values (only populated under the overwrite conflict policy).
	Updates map[string]string
	// Conflicts records existing tags that disagreed with desired values.
	Conflicts []model.Conflict
	// Violations records policy problems that tagging cannot fix (e.g. a
	// required tag with no derivable value).
	Violations []model.Violation
}

// NoOp reports whether the plan requires no AWS writes and reports nothing.
func (p Plan) NoOp() bool {
	return len(p.Adds) == 0 && len(p.Updates) == 0 &&
		len(p.Conflicts) == 0 && len(p.Violations) == 0
}

// HasChanges reports whether any tag would be created or updated.
func (p Plan) HasChanges() bool {
	return len(p.Adds) > 0 || len(p.Updates) > 0
}

// ApplyTags returns the combined add/update set as a single map.
func (p Plan) ApplyTags() map[string]string {
	out := make(map[string]string, len(p.Adds)+len(p.Updates))
	for k, v := range p.Adds {
		out[k] = v
	}
	for k, v := range p.Updates {
		out[k] = v
	}
	return out
}

// Engine evaluates the tag policy against observed resource state.
type Engine struct {
	cfg *config.Config
}

// New creates a policy engine bound to a configuration.
func New(cfg *config.Config) *Engine {
	return &Engine{cfg: cfg}
}

// Plan compares the event-level desired tags against the tags currently on
// the resource and computes adds, updates, conflicts, and violations.
//
// Desired values win over nothing: existing tags that already match are
// left alone, existing tags that disagree are reported as conflicts and
// resolved according to the configured conflict policy (preserve keeps the
// existing value; overwrite replaces it).
func (e *Engine) Plan(resourceID string, desired, current map[string]string) Plan {
	p := Plan{Adds: map[string]string{}, Updates: map[string]string{}}

	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic ordering for logs and tests

	for _, k := range keys {
		want := identity.SanitizeTagValue(desired[k])
		if want == "" {
			continue
		}
		have, ok := current[k]
		switch {
		case !ok || have == "":
			p.Adds[k] = want
		case have == want:
			// Already compliant.
		default:
			resolution := "preserved"
			if e.cfg.ConflictPolicy == config.ConflictOverwrite {
				p.Updates[k] = want
				resolution = "overwritten"
			}
			p.Conflicts = append(p.Conflicts, model.Conflict{
				ResourceID: resourceID,
				Tag:        k,
				Existing:   have,
				Desired:    want,
				Resolution: resolution,
			})
		}
	}

	for _, k := range RequiredTags {
		if _, inDesired := desired[k]; inDesired {
			continue
		}
		if v, ok := current[k]; !ok || v == "" {
			p.Violations = append(p.Violations, model.Violation{
				Code:    "missing-required-tag",
				Message: fmt.Sprintf("resource %s has no %q tag and no value could be derived for it", resourceID, k),
			})
		}
	}

	return p
}

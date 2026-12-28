// Package policy decides which tags a created resource must carry and
// compares them against the tags already present. It never calls AWS; it is
// pure logic so it can be exhaustively unit-tested offline.
package policy

import (
	"fmt"
	"sort"
	"strings"

	"tagcompliance/internal/events"
)

// Status is the outcome of evaluating one resource.
type Status string

const (
	// StatusCompliant: resource already carries every required tag with the
	// expected value. Nothing to do.
	StatusCompliant Status = "compliant"
	// StatusRemediate: missing tags must be added (or dry-run would add them).
	StatusRemediate Status = "remediate"
	// StatusConflict: an existing tag disagrees with the enforced value. The
	// pipeline reports but never overwrites.
	StatusConflict Status = "conflict"
	// StatusSkipped: resource intentionally not processed (ASG-managed,
	// unsupported event, failed API call, unmapped account...).
	StatusSkipped Status = "skipped"
)

// Decision is the evaluation result for one resource.
type Decision struct {
	ResourceID   string
	ResourceType string
	AccountID    string
	Region       string
	Status       Status
	// Enforced maps tag key -> required value for tags that must exist.
	Enforced map[string]string
	// Missing lists required tags absent from existing tags.
	Missing []string
	// Conflicts lists existing-tag disagreements as "key=existing!={wanted}".
	Conflicts []string
	// SkipReason is set when Status == StatusSkipped.
	SkipReason string
	// CreatedBy is the resolved creator identity (for auditing).
	CreatedBy string
}

// Evaluator resolves account->environment mappings and caller identity into
// tag requirements.
type Evaluator struct {
	// AccountEnv maps account ID -> environment (dev/qa/prod).
	AccountEnv map[string]string
	// RequiredTags is the list of tag keys every resource must carry.
	RequiredTags []string
	// ManagedByDefault is applied when managedby is absent and no default is
	// configured; empty means "violation".
	ManagedByDefault string
	// AllowedRoleARNs: assumed roles not in this list are rejected.
	AllowedRoleARNs []string
}

// Result of Evaluate for one resource.
type Result struct {
	Decision Decision
	Err      error
}

// Evaluate decides required tags for every resource in the event.
func (ev Evaluator) Evaluate(evt *events.CloudTrailEvent) []Result {
	if evt.ErrorCode != "" {
		return skippedResults(evt, fmt.Sprintf("failed API call: %s", evt.ErrorCode))
	}
	if !events.EventType(evt.EventName).Supported() {
		return skippedResults(evt, fmt.Sprintf("unsupported event %s", evt.EventName))
	}
	if len(evt.Resources) == 0 {
		return skippedResults(evt, "no resources in event")
	}
	if evt.IsASGManaged() {
		return skippedResults(evt, "auto-scaling managed resource")
	}

	env, ok := ev.AccountEnv[evt.AccountID]
	if !ok {
		return skippedResults(evt, fmt.Sprintf("account %s has no environment mapping", evt.AccountID))
	}

	// Cross-account role allowlist.
	if evt.Caller.ViaRole && !ev.roleAllowed(evt.Caller.RoleARN) {
		return skippedResults(evt, fmt.Sprintf("role %s not allowlisted", evt.Caller.RoleARN))
	}

	createdBy := evt.Caller.DisplayName()
	existing := evt.ExistingTags()

	var out []Result
	for _, res := range evt.Resources {
		enforced := map[string]string{
			"environment": env,
			"createdby":   createdBy,
		}
		// managedby: keep existing if present, else configured default,
		// else it stays a violation (missing).
		if v, ok := existing["managedby"]; ok && v != "" {
			enforced["managedby"] = v
		} else if ev.ManagedByDefault != "" {
			enforced["managedby"] = ev.ManagedByDefault
		}

		d := Decision{
			ResourceID:   res.ID,
			ResourceType: res.Type,
			AccountID:    evt.AccountID,
			Region:       evt.AWSRegion,
			Enforced:     enforced,
			CreatedBy:    createdBy,
		}

		conflict := false
		for _, key := range ev.RequiredTags {
			want, required := enforced[key]
			if !required {
				continue // not enforced for this resource (e.g. managedby w/o default)
			}
			have, present := existing[key]
			switch {
			case !present || have == "":
				d.Missing = append(d.Missing, key)
			case have != want:
				d.Conflicts = append(d.Conflicts, fmt.Sprintf("%s=%s!=%s", key, have, want))
				conflict = true
			}
		}
		sort.Strings(d.Missing)
		sort.Strings(d.Conflicts)

		switch {
		case conflict:
			d.Status = StatusConflict
		case len(d.Missing) > 0:
			d.Status = StatusRemediate
		default:
			d.Status = StatusCompliant
		}
		out = append(out, Result{Decision: d})
	}
	return out
}

func (ev Evaluator) roleAllowed(roleARN string) bool {
	if roleARN == "" {
		return false
	}
	lower := strings.ToLower(roleARN)
	for _, allowed := range ev.AllowedRoleARNs {
		if strings.ToLower(strings.TrimSpace(allowed)) == lower {
			return true
		}
	}
	return false
}

func skippedResults(evt *events.CloudTrailEvent, reason string) []Result {
	var out []Result
	for _, res := range evt.Resources {
		out = append(out, Result{Decision: Decision{
			ResourceID:   res.ID,
			ResourceType: res.Type,
			AccountID:    evt.AccountID,
			Region:       evt.AWSRegion,
			Status:       StatusSkipped,
			SkipReason:   reason,
			CreatedBy:    evt.Caller.DisplayName(),
		}})
	}
	if len(out) == 0 {
		out = append(out, Result{Decision: Decision{Status: StatusSkipped, SkipReason: reason}})
	}
	return out
}

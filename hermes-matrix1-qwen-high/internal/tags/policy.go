// Package tags evaluates tag compliance for created resources and computes
// the minimal set of tag mutations needed to reach compliance.
package tags

import (
	"fmt"
	"sort"
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

// Required tag keys enforced by this pipeline.
const (
	TagEnvironment = "environment"
	TagManagedBy   = "managedby"
	TagCreatedBy   = "createdby"
)

// Severity classifies a finding.
type Severity string

const (
	SeverityCompliant Severity = "compliant"
	SeverityConflict  Severity = "conflict"  // existing tag disagrees with policy
	SeverityViolation Severity = "violation" // required tag missing
	SeveritySkipped   Severity = "skipped"   // e.g. ASG-managed instance
)

// Finding is one evaluation result for one resource.
type Finding struct {
	ResourceType events.ResourceType `json:"resourceType"`
	ResourceID   string              `json:"resourceId"`
	Severity     Severity            `json:"severity"`
	Tag          string              `json:"tag,omitempty"`
	Existing     string              `json:"existing,omitempty"`
	Expected     string              `json:"expected,omitempty"`
	Detail       string              `json:"detail,omitempty"`
}

func (f Finding) String() string {
	if f.Tag == "" {
		return fmt.Sprintf("%s %s: %s (%s)", f.ResourceType, f.ResourceID, f.Severity, f.Detail)
	}
	return fmt.Sprintf("%s %s: %s on %q existing=%q expected=%q",
		f.ResourceType, f.ResourceID, f.Severity, f.Tag, f.Existing, f.Expected)
}

// Environment map resolves source accounts to environment names.
// Configured as e.g. {"111111111111": "dev", "222222222222": "prod"}.
type EnvironmentMap map[string]string

// Policy is the tag compliance configuration.
type Policy struct {
	// Environments maps AWS account IDs to environment names.
	Environments EnvironmentMap
	// DefaultEnvironment is used when an account is unmapped. If empty,
	// unmapped accounts produce a violation rather than a guess.
	DefaultEnvironment string
	// ManagedByValue is the value applied to the managedby tag when the
	// caller did not supply one. If empty and the caller supplied none,
	// a violation is reported and no tag is written.
	ManagedByValue string
	// AllowedRoleARNs restricts which cross-account role ARNs are trusted
	// as createdby derivations. Empty means allow any.
	AllowedRoleARNs map[string]bool
	// SkipASGManaged drops instances carrying aws:autoscaling:groupName.
	SkipASGManaged bool
}

// Evaluator applies a Policy to parsed events.
type Evaluator struct {
	policy Policy
}

func NewEvaluator(p Policy) *Evaluator { return &Evaluator{policy: p} }

// Evaluate returns findings plus the tag mutations required to remediate.
// existingTags are the tags currently on the resource (from the event's
// request tags or a live describe). Mutations never overwrite an existing
// valid tag; conflicts are reported instead.
func (ev *Evaluator) Evaluate(target events.Target, existingTags map[string]string) ([]Finding, map[string]string, error) {
	if target.ID == "" {
		return nil, nil, fmt.Errorf("target with empty resource ID")
	}

	if ev.policy.SkipASGManaged && target.ASGManaged {
		return []Finding{{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeveritySkipped, Detail: "managed by Auto Scaling Group",
		}}, nil, nil
	}

	if !ev.policy.AllowedRoleAllowed(target.CallerARN) {
		return []Finding{{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityConflict, Tag: TagCreatedBy,
			Existing: target.CallerARN,
			Detail:   "caller role is not in the allowlist; refusing to attribute createdby",
		}}, nil, fmt.Errorf("caller %q not allowlisted", target.CallerARN)
	}

	var findings []Finding
	mutations := map[string]string{}

	merged := mergeTags(existingTags, target.RequestTags)

	// environment: derived from the source account mapping.
	env, mapped := ev.policy.EnvironmentFor(target.AccountID)
	if !mapped && ev.policy.DefaultEnvironment == "" {
		findings = append(findings, Finding{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityViolation, Tag: TagEnvironment,
			Detail: fmt.Sprintf("account %s is not mapped to an environment", target.AccountID),
		})
	} else {
		findings = append(findings, ev.checkTag(merged, target, TagEnvironment, env)...)
		// Only write the tag when missing; an existing valid tag is preserved.
		if existing, ok := merged[TagEnvironment]; (!ok || existing == "") && env != "" {
			mutations[TagEnvironment] = env
		}
	}

	// createdby: derived from the caller identity.
	if target.CallerARN == "" {
		findings = append(findings, Finding{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityViolation, Tag: TagCreatedBy,
			Detail: "could not derive caller identity from event",
		})
	} else {
		findings = append(findings, ev.checkTag(merged, target, TagCreatedBy, target.CallerARN)...)
		if existing, ok := merged[TagCreatedBy]; (!ok || existing == "") && target.CallerARN != "" {
			mutations[TagCreatedBy] = target.CallerARN
		}
	}

	// managedby: required; caller-supplied wins, else policy default.
	managedBy := merged[TagManagedBy]
	if managedBy == "" {
		managedBy = ev.policy.ManagedByValue
	}
	if managedBy == "" {
		findings = append(findings, Finding{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityViolation, Tag: TagManagedBy,
			Detail: "managedby missing and no policy default configured",
		})
	} else {
		findings = append(findings, ev.checkTag(merged, target, TagManagedBy, managedBy)...)
		if existing, ok := merged[TagManagedBy]; (!ok || existing == "") && managedBy != "" {
			mutations[TagManagedBy] = managedBy
		}
	}

	return findings, mutations, nil
}

// checkTag compares the desired value against existing/merged tags and emits
// compliant/conflict/violation findings. Existing values are authoritative:
// a mismatch is a conflict, never silently overwritten.
func (ev *Evaluator) checkTag(merged map[string]string, target events.Target, key, desired string) []Finding {
	out := []Finding{}
	existing, present := merged[key]
	switch {
	case !present || existing == "":
		out = append(out, Finding{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityViolation, Tag: key, Expected: desired,
			Detail: "required tag missing",
		})
	case existing != desired:
		out = append(out, Finding{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityConflict, Tag: key,
			Existing: existing, Expected: desired,
			Detail: "existing tag preserved; value differs from policy",
		})
	default:
		out = append(out, Finding{
			ResourceType: target.Type, ResourceID: target.ID,
			Severity: SeverityCompliant, Tag: key, Existing: existing,
		})
	}
	return out
}

// EnvironmentFor resolves the environment for an account.
func (p Policy) EnvironmentFor(accountID string) (string, bool) {
	if env, ok := p.Environments[accountID]; ok && env != "" {
		return env, true
	}
	if p.DefaultEnvironment != "" {
		return p.DefaultEnvironment, false
	}
	return "", false
}

// AllowedRoleAllowed reports whether a caller ARN is trusted.
func (p Policy) AllowedRoleAllowed(callerARN string) bool {
	if len(p.AllowedRoleARNs) == 0 {
		return true // no allowlist configured: allow all
	}
	return p.AllowedRoleARNs[callerARN]
}

// mergeTags overlays request tags on existing tags; existing wins on clash
// only when non-empty (callers may not pass pre-existing empty values).
func mergeTags(existing, request map[string]string) map[string]string {
	out := make(map[string]string, len(existing)+len(request))
	for k, v := range existing {
		out[k] = v
	}
	for k, v := range request {
		if _, ok := out[k]; !ok || out[k] == "" {
			out[k] = v
		}
	}
	return out
}

// SortFindings gives deterministic ordering for logs and tests.
func SortFindings(f []Finding) {
	sort.SliceStable(f, func(i, j int) bool {
		if f[i].ResourceID != f[j].ResourceID {
			return f[i].ResourceID < f[j].ResourceID
		}
		return strings.Compare(f[i].Tag, f[j].Tag) < 0
	})
}

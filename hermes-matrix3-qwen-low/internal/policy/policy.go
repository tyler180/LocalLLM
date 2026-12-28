// Package policy implements the tag compliance rules: which tags are
// mandatory, how environment is enforced from account mappings, how
// pre-existing tags are preserved, and how conflicts are reported.
package policy

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"tagpipeline/internal/events"
)

// RequiredTags are the tag keys every managed resource must carry.
var RequiredTags = []string{"environment", "managedby", "createdby"}

// ProtectedPrefixes are AWS-reserved prefixes that must never be overwritten.
var ProtectedPrefixes = []string{"aws:"}

// Violation is a single compliance problem found on a resource.
type Violation struct {
	ResourceID string
	Kind       string
	Code       string // missing_tag | conflict | asg_managed | unmanaged_account
	Message    string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s[%s] %s: %s", v.Code, v.ResourceID, v.Kind, v.Message)
}

// Config drives enforcement.
type Config struct {
	// AccountEnvironment maps AWS account IDs to their environment
	// (dev/qa/prod), e.g. {"111122223333": "prod"}.
	AccountEnvironment map[string]string
	// ManagedBy is the value written for the managedby tag when it is missing.
	ManagedBy string
	// DryRun when true, tag mutations are planned but not applied.
	DryRun bool
}

// ValidEnvironments is the allowed set of environment values.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// ApplyPlan is the outcome of reconciling desired tags with existing tags.
type ApplyPlan struct {
	// Add maps resourceID -> tags that would be created/updated.
	Add map[string]map[string]string
	// Skip lists resources not to be touched and why.
	Skipped map[string]string
}

// DesiredTags computes the desired tag set for a resource given the event
// context. environment comes from the account mapping; managedby comes from
// config; createdby comes from the resolved caller identity.
func DesiredTags(cfg Config, account, createdBy string) (map[string]string, error) {
	env, ok := cfg.AccountEnvironment[account]
	if !ok {
		return nil, fmt.Errorf("account %s has no environment mapping", account)
	}
	if !ValidEnvironments[env] {
		return nil, fmt.Errorf("account %s maps to invalid environment %q", account, env)
	}
	managedBy := strings.TrimSpace(cfg.ManagedBy)
	if managedBy == "" {
		return nil, errors.New("managedby value is not configured")
	}
	tags := map[string]string{
		"environment": env,
		"managedby":   managedBy,
		"createdby":   createdBy,
	}
	if createdBy == "" || createdBy == "unknown" {
		return nil, fmt.Errorf("could not resolve createdby for account %s", account)
	}
	return tags, nil
}

// Reconcile merges desired tags with existing tags:
//   - existing tags are preserved unless they are missing (added) or
//     explicitly conflict with a desired value (reported, never overwritten
//     silently);
//   - aws:-prefixed existing tags are never touched;
//   - resources with managed-service tags (Auto Scaling etc.) are skipped.
func Reconcile(cfg Config, account, createdBy string, existing []events.Tag, managed bool) (*ApplyPlan, []Violation, error) {
	plan := &ApplyPlan{Add: map[string]map[string]string{}, Skipped: map[string]string{}}
	var violations []Violation
	if managed {
		plan.Skipped["asg"] = "created by a managed service (Auto Scaling/EMR/EB)"
		return plan, violations, nil
	}
	desired, err := DesiredTags(cfg, account, createdBy)
	if err != nil {
		return nil, nil, err
	}
	existingMap := map[string]string{}
	for _, t := range existing {
		if isProtected(t.Key) {
			continue
		}
		existingMap[t.Key] = t.Value
	}
	add := map[string]string{}
	for k, want := range desired {
		have, ok := existingMap[k]
		if !ok {
			add[k] = want
			continue
		}
		if have != want {
			violations = append(violations, Violation{
				Code:    "conflict",
				Message: fmt.Sprintf("tag %s is %q but policy requires %q; preserving existing value", k, have, want),
			})
		}
	}
	for _, req := range RequiredTags {
		if _, ok := existingMap[req]; !ok && desired[req] == "" {
			violations = append(violations, Violation{
				Code:    "missing_tag",
				Message: fmt.Sprintf("required tag %q absent", req),
			})
		}
	}
	if len(add) > 0 {
		plan.Add[""] = add
	}
	return plan, violations, nil
}

func isProtected(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	for _, p := range ProtectedPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// CheckExisting reports violations for a resource that already exists.
func CheckExisting(resourceID, kind string, existing []events.Tag, account string, cfg Config) []Violation {
	var out []Violation
	if _, ok := cfg.AccountEnvironment[account]; !ok {
		out = append(out, Violation{ResourceID: resourceID, Kind: kind, Code: "unmanaged_account",
			Message: "resource account has no environment mapping"})
	}
	have := map[string]string{}
	for _, t := range existing {
		if !isProtected(t.Key) {
			have[t.Key] = t.Value
		}
	}
	for _, req := range RequiredTags {
		if have[req] == "" {
			out = append(out, Violation{ResourceID: resourceID, Kind: kind, Code: "missing_tag",
				Message: fmt.Sprintf("required tag %q absent", req)})
		}
	}
	return out
}

// SortViolations gives deterministic output for logs/tests.
func SortViolations(vs []Violation) {
	sort.Slice(vs, func(i, j int) bool {
		if vs[i].Code != vs[j].Code {
			return vs[i].Code < vs[j].Code
		}
		if vs[i].ResourceID != vs[j].ResourceID {
			return vs[i].ResourceID < vs[j].ResourceID
		}
		return vs[i].Message < vs[j].Message
	})
}

// Package policy implements the tag compliance rules: required tags,
// environment derivation from account mappings, allowlisted cross-account
// role resolution, conflict detection, and Auto Scaling Group skip logic.
//
// The package is pure computation. It never contacts AWS; the pipeline
// layer supplies current tags and executes the resulting plan.
package policy

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

// Well-known tag keys.
const (
	TagEnvironment = "environment"
	TagManagedBy   = "managedby"
	TagCreatedBy   = "createdby"

	// ASGGroupTag is applied by Auto Scaling to instances it launches.
	// Instances carrying it are managed by an ASG and must be skipped.
	ASGGroupTag = "aws:autoscaling:groupName"
)

// ActionKind describes what the pipeline intends to do with a tag.
type ActionKind string

const (
	ActionCreate   ActionKind = "create"   // tag is missing; create it
	ActionPreserve ActionKind = "preserve" // tag exists with the desired value; no-op
	ActionConflict ActionKind = "preserve" // tag exists with a different value; report, never overwrite
	ActionSkip     ActionKind = "skip"     // resource skipped entirely
)

// TagAction is a single planned tag operation.
type TagAction struct {
	Key      string
	Value    string
	Kind     ActionKind
	Reason   string // populated for conflicts and skips
	Existing string // current value when Kind is ActionPreserve or ActionConflict
}

// Violation is a compliance finding that does not block tag creation.
type Violation struct {
	Code    string // e.g. "unmapped_account", "role_not_allowlisted"
	Message string
}

// Plan is the outcome of evaluating one resource against the policy.
type Plan struct {
	Resource   events.Resource
	Actions    []TagAction
	Violations []Violation
	SkipReason string // non-empty when the resource is skipped
}

// AccountMapping maps one AWS account to its compliance environment and,
// optionally, an explicit cross-account role ARN.
type AccountMapping struct {
	Environment string `json:"environment"`
	RoleARN     string `json:"role_arn,omitempty"`
}

// Config is the tunable compliance policy, loaded from JSON.
type Config struct {
	// PipelineAccountID is the account the Lambda itself runs in.
	// Resources created in this account are tagged in-place; everything
	// else requires an allowlisted cross-account role.
	PipelineAccountID string `json:"pipeline_account_id"`

	// DryRun computes plans without executing tag writes. Defaults to true
	// when unset; operators must explicitly opt into writes.
	DryRun *bool `json:"dry_run,omitempty"`

	// RequiredTags lists tag keys every resource must carry.
	// Defaults to ["managedby", "createdby"].
	RequiredTags []string `json:"required_tags,omitempty"`

	// DefaultManagedBy is used for the managedby tag when the caller did
	// not supply one at creation time.
	DefaultManagedBy string `json:"default_managed_by,omitempty"`

	// AccountMappings maps account IDs to environments (dev/qa/prod) and
	// optional explicit cross-account role ARNs.
	AccountMappings map[string]AccountMapping `json:"account_mappings"`

	// CrossAccountRoleARNs is the allowlist of role ARNs the pipeline may
	// assume in member accounts. Entries may end with "*" as a suffix
	// wildcard, e.g. "arn:aws:iam::*:role/TagComplianceRole".
	CrossAccountRoleARNs []string `json:"cross_account_role_arns,omitempty"`

	// DefaultCrossAccountRoleName is the role name assumed in member
	// accounts when a mapping does not specify role_arn.
	// Defaults to "TagComplianceRole".
	DefaultCrossAccountRoleName string `json:"default_cross_account_role_name,omitempty"`

	// AllowUnmappedAccounts permits tagging resources in accounts without
	// an environment mapping (required tags are still enforced, but an
	// "unmapped_account" violation is reported). Defaults to false:
	// unmapped accounts are skipped.
	AllowUnmappedAccounts bool `json:"allow_unmapped_accounts,omitempty"`

	// MaxRetries for throttling/transient API errors. Defaults to 3.
	MaxRetries int `json:"max_retries,omitempty"`
}

// DefaultConfig returns a safe default configuration: dry-run enabled,
// managedby+createdby required, three retries.
func DefaultConfig() Config {
	dryRun := true
	return Config{
		DryRun:       &dryRun,
		RequiredTags: []string{TagManagedBy, TagCreatedBy},
		MaxRetries:   3,
	}
}

// ParseConfig decodes and validates a policy config document.
func ParseConfig(data []byte) (Config, error) {
	cfg := DefaultConfig()
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse policy config: %w", err)
	}
	if cfg.DryRun == nil {
		dry := true
		cfg.DryRun = &dry
	}
	if len(cfg.RequiredTags) == 0 {
		cfg.RequiredTags = []string{TagManagedBy, TagCreatedBy}
	}
	if cfg.DefaultCrossAccountRoleName == "" {
		cfg.DefaultCrossAccountRoleName = "TagComplianceRole"
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 3
	}
	for acct, m := range cfg.AccountMappings {
		if acct == "" {
			return Config{}, fmt.Errorf("policy config: empty account ID in account_mappings")
		}
		env := strings.ToLower(strings.TrimSpace(m.Environment))
		if env == "" {
			return Config{}, fmt.Errorf("policy config: account %s has no environment", acct)
		}
		if env != "dev" && env != "qa" && env != "prod" {
			return Config{}, fmt.Errorf("policy config: account %s has invalid environment %q (want dev, qa or prod)", acct, m.Environment)
		}
		m.Environment = env
		cfg.AccountMappings[acct] = m
	}
	return cfg, nil
}

// IsDryRun reports whether writes are disabled.
func (c Config) IsDryRun() bool {
	return c.DryRun == nil || *c.DryRun
}

// Evaluated describes the result of policy evaluation for one resource.
type Evaluated struct {
	Plan       Plan
	RoleARN    string // cross-account role to assume, empty for the home account
	SkipReason string // non-empty when the resource must not be tagged
	Violations []Violation
}

// Evaluator applies a Config to resources.
type Evaluator struct {
	cfg Config
}

// NewEvaluator builds an Evaluator from a validated Config.
func NewEvaluator(cfg Config) *Evaluator { return &Evaluator{cfg: cfg} }

// IsDryRun reports whether the configured policy disables tag writes.
func (e *Evaluator) IsDryRun() bool { return e.cfg.IsDryRun() }

// ResolveRole returns the cross-account role ARN for a member account, or
// "" for the pipeline's home account. It enforces the allowlist and
// returns an error when the role for an account is not allowlisted.
func (e *Evaluator) ResolveRole(accountID string) (string, error) {
	if accountID == "" {
		return "", fmt.Errorf("resource has no resolvable account ID")
	}
	if accountID == e.cfg.PipelineAccountID {
		return "", nil
	}
	arn := ""
	if m, ok := e.cfg.AccountMappings[accountID]; ok && m.RoleARN != "" {
		arn = m.RoleARN
	} else {
		arn = fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, e.cfg.DefaultCrossAccountRoleName)
	}
	if !arnAllowed(arn, e.cfg.CrossAccountRoleARNs) {
		return arn, fmt.Errorf("cross-account role %s for account %s is not in the allowlist", arn, accountID)
	}
	return arn, nil
}

// RoleARNFor returns the cross-account role ARN for an account, or "" for
// the pipeline's home account. It performs no allowlist enforcement; use
// ResolveRole for validated resolution.
func (e *Evaluator) RoleARNFor(accountID string) string {
	arn, err := e.ResolveRole(accountID)
	if err != nil {
		return ""
	}
	return arn
}

// Evaluate computes the tagging plan for one resource, given the tags the
// resource currently carries (from DescribeTags / ListTagsForResource).
func (e *Evaluator) Evaluate(res events.Resource, existing []events.Tag) Evaluated {
	out := Evaluated{}
	plan := Plan{Resource: res}

	// skip finishes evaluation early with a reason and (optionally) a violation.
	skip := func(reason string, v ...Violation) Evaluated {
		out.SkipReason = reason
		out.Violations = append(out.Violations, v...)
		plan.SkipReason = reason
		plan.Violations = out.Violations
		return Evaluated{Plan: plan, RoleARN: out.RoleARN, SkipReason: out.SkipReason, Violations: out.Violations}
	}

	// 1. Resolve target account / cross-account role.
	roleARN, roleErr := e.ResolveRole(res.AccountID)
	out.RoleARN = roleARN
	if roleErr != nil {
		return skip("role_not_allowlisted", Violation{Code: "role_not_allowlisted", Message: roleErr.Error()})
	}

	// 2. Environment mapping.
	mapping, mapped := e.cfg.AccountMappings[res.AccountID]
	if !mapped {
		if !e.cfg.AllowUnmappedAccounts {
			return skip("unmapped_account", Violation{
				Code:    "unmapped_account",
				Message: fmt.Sprintf("account %s has no environment mapping", res.AccountID),
			})
		}
		out.Violations = append(out.Violations, Violation{
			Code:    "unmapped_account",
			Message: fmt.Sprintf("account %s has no environment mapping; tagging without environment", res.AccountID),
		})
	}

	// 3. Auto Scaling Group managed resources are skipped: the ASG owns
	//    their lifecycle tagging.
	if hasTag(existing, ASGGroupTag) || hasTag(res.RequestedTags, ASGGroupTag) {
		return skip("autoscaling_managed")
	}

	// 4. Build the desired tag set.
	desired := map[string]string{}
	order := []string{}
	add := func(key, value string) {
		if value == "" {
			return
		}
		if _, ok := desired[key]; !ok {
			order = append(order, key)
		}
		desired[key] = value
	}

	if mapped {
		add(TagEnvironment, mapping.Environment)
	}
	// managedby: caller-supplied at creation wins, else the configured default.
	managedBy := tagValue(res.RequestedTags, TagManagedBy)
	if managedBy == "" {
		managedBy = e.cfg.DefaultManagedBy
	}
	add(TagManagedBy, managedBy)
	// createdby: always derived from the caller identity, including the
	// assumed role chain.
	add(TagCreatedBy, res.Caller.CreatedBy())

	// Any other required keys the caller supplied are honored as-is.
	for _, key := range e.cfg.RequiredTags {
		if _, ok := desired[key]; ok {
			continue
		}
		add(key, tagValue(res.RequestedTags, key))
	}

	// 5. Diff desired vs existing. Existing tags are never overwritten.
	sort.Strings(order)
	for _, key := range order {
		want := desired[key]
		cur, exists := tagLookup(existing, key)
		switch {
		case !exists:
			plan.Actions = append(plan.Actions, TagAction{Key: key, Value: want, Kind: ActionCreate})
		case cur == want:
			plan.Actions = append(plan.Actions, TagAction{Key: key, Value: want, Kind: ActionPreserve})
		default:
			plan.Actions = append(plan.Actions, TagAction{
				Key: key, Value: want, Kind: ActionConflict, Existing: cur,
				Reason: fmt.Sprintf("resource already has %s=%q; preserving existing value", key, cur),
			})
			out.Violations = append(out.Violations, Violation{
				Code:    "tag_conflict",
				Message: fmt.Sprintf("%s on %s conflicts with desired %s=%q; existing value %q preserved", key, res.ID, key, want, cur),
			})
		}
	}

	// Preserve-existing report for tags the policy does not manage.
	for _, t := range existing {
		if _, wanted := desired[t.Key]; !wanted && t.Key != "" && !strings.HasPrefix(t.Key, "aws:") {
			plan.Actions = append(plan.Actions, TagAction{Key: t.Key, Value: t.Value, Kind: ActionPreserve, Reason: "not policy-managed"})
		}
	}

	out.Plan = plan
	out.Violations = mergeViolations(out.Violations, plan.Violations)
	plan.Violations = out.Violations
	return out
}

func mergeViolations(a, b []Violation) []Violation {
	seen := map[string]bool{}
	var out []Violation
	for _, v := range append(append([]Violation{}, a...), b...) {
		k := v.Code + "|" + v.Message
		if !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}

// arnAllowed supports exact matches and patterns containing a single "*"
// wildcard, e.g. "arn:aws:iam::*:role/TagComplianceRole".
func arnAllowed(arn string, allowlist []string) bool {
	for _, pattern := range allowlist {
		if pattern == arn {
			return true
		}
		if strings.Count(pattern, "*") == 1 && globMatch(pattern, arn) {
			return true
		}
	}
	return false
}

// globMatch reports whether s matches a pattern with exactly one "*".
func globMatch(pattern, s string) bool {
	i := strings.Index(pattern, "*")
	prefix, suffix := pattern[:i], pattern[i+1:]
	return strings.HasPrefix(s, prefix) && strings.HasSuffix(s, suffix) && len(s) >= len(prefix)+len(suffix)
}

func tagLookup(tags []events.Tag, key string) (string, bool) {
	for _, t := range tags {
		if t.Key == key {
			return t.Value, true
		}
	}
	return "", false
}

func tagValue(tags []events.Tag, key string) string {
	v, _ := tagLookup(tags, key)
	return v
}

func hasTag(tags []events.Tag, key string) bool {
	_, ok := tagLookup(tags, key)
	return ok
}

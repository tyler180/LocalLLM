// Package policy holds the compliance rules: account->environment mapping,
// cross-account role allowlisting, desired-tag derivation, tag plan
// computation (preserve/conflict/skip), and error classification that drives
// SQS retry semantics. SDK-free by design.
package policy

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/example/tag-compliance/internal/event"
)

const (
	// EnvDryRun controls write behavior. When unset or invalid, dry-run is
	// ENABLED by default: the pipeline logs intended actions but never calls
	// tagging APIs.
	EnvDryRun = "DRY_RUN"
	// EnvAccountsJSON maps AWS account IDs to environments:
	// {"111111111111":"dev","222222222222":"prod"}
	EnvAccountsJSON = "ACCOUNT_ENV_MAP"
	// EnvManagedByDefault is applied when the creating request did not set a
	// managedby tag and no other default is configured.
	EnvManagedByDefault = "MANAGED_BY_DEFAULT"
	// EnvAllowlistJSON is a JSON array of IAM role ARNs the Lambda may assume
	// in member accounts (cross-account tagging role allowlist).
	EnvAllowlistJSON = "ROLE_ALLOWLIST"
	// EnvMaxConcurrency bounds in-batch resource processing (default 5).
	EnvMaxConcurrency = "MAX_CONCURRENCY"

	DefaultMaxConcurrency = 5
	RequiredTagEnv        = "environment"
	RequiredTagManagedBy  = "managedby"
	RequiredTagCreatedBy  = "createdby"

	// AutoScalingGroupTag marks instances managed by an Auto Scaling group;
	// those are skipped so ASG tag policies remain authoritative.
	AutoScalingGroupTag = "aws:autoscaling:groupName"
)

// Config is the pipeline configuration, resolvable from environment
// variables so the same code runs in Lambda and in tests.
type Config struct {
	DryRun            bool
	EnvironmentByAcct map[string]string
	ManagedByDefault  string
	RoleAllowlist     []string
	MaxConcurrency    int
	// HomeAccount is the account running the pipeline. Resources created in
	// the home account are tagged with in-account credentials; other accounts
	// require an allowlisted cross-account role.
	HomeAccount string
}

// ConfigError marks a configuration problem (non-retryable, operator fix).
type ConfigError struct{ Msg string }

func (e *ConfigError) Error() string { return e.Msg }

// LoadFromEnv builds a Config. A missing DRY_RUN (or an unparseable value)
// defaults to dry-run = true, per the "safe by default" requirement.
func LoadFromEnv() (*Config, error) {
	cfg := &Config{
		DryRun:            true,
		EnvironmentByAcct: map[string]string{},
		MaxConcurrency:    DefaultMaxConcurrency,
	}
	if v := os.Getenv(EnvDryRun); v != "" {
		b, err := strconv.ParseBool(v)
		if err == nil {
			cfg.DryRun = b
		}
	}
	if v := os.Getenv(EnvAccountsJSON); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.EnvironmentByAcct); err != nil {
			return nil, &ConfigError{Msg: "ACCOUNT_ENV_MAP is not valid JSON: " + err.Error()}
		}
	}
	cfg.ManagedByDefault = os.Getenv(EnvManagedByDefault)
	if v := os.Getenv(EnvAllowlistJSON); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.RoleAllowlist); err != nil {
			return nil, &ConfigError{Msg: "ROLE_ALLOWLIST is not valid JSON: " + err.Error()}
		}
	}
	if v := os.Getenv(EnvMaxConcurrency); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, &ConfigError{Msg: "MAX_CONCURRENCY must be a positive integer"}
		}
		cfg.MaxConcurrency = n
	}
	return cfg, nil
}

// EnvironmentForAccount returns the configured environment (dev/qa/prod/...)
// for an account, or an error when the account is unmapped.
func (c *Config) EnvironmentForAccount(accountID string) (string, error) {
	if accountID == "" {
		return "", &ConfigError{Msg: "event has no account id"}
	}
	env, ok := c.EnvironmentByAcct[accountID]
	if !ok || env == "" {
		return "", &ConfigError{Msg: "account " + accountID + " is not mapped to an environment"}
	}
	return env, nil
}

// CrossAccountRoleARN builds the role to assume in a member account and
// validates it against the allowlist. The role name is fixed so member
// accounts deploy a single, known role (see terraform module).
func (c *Config) CrossAccountRoleARN(memberAccount string) (string, error) {
	arn := fmt.Sprintf("arn:aws:iam::%s:role/%s", memberAccount, c.CrossAccountRoleName())
	if !c.RoleAllowed(arn) {
		return "", &ConfigError{Msg: "role " + arn + " is not in ROLE_ALLOWLIST; refusing to assume"}
	}
	return arn, nil
}

// CrossAccountRoleName is the conventional role name member accounts deploy.
func (c *Config) CrossAccountRoleName() string { return "TagComplianceRole" }

// RoleAllowed checks the allowlist. Entries may be exact ARNs or ARN
// patterns ending in "*" (e.g. arn:aws:iam::111111111111:role/Tag*).
func (c *Config) RoleAllowed(arn string) bool {
	for _, entry := range c.RoleAllowlist {
		if entry == arn {
			return true
		}
		if strings.HasSuffix(entry, "*") && strings.HasPrefix(arn, strings.TrimSuffix(entry, "*")) {
			return true
		}
	}
	return false
}

// SkipReason and plan outcomes:

// PlanOutcome describes what should happen to a resource after comparing
// desired tags with existing tags.
type PlanOutcome struct {
	ResourceID string
	// Add contains the missing tags to apply (existing valid tags are always
	// preserved; we never delete or overwrite).
	Add map[string]string
	// Conflicts lists existing tags whose value differs from the desired one.
	Conflicts []Conflict
	// Skipped is true when the resource must not be tagged at all.
	Skipped   bool
	SkipCause string // "autoscaling" | "already-compliant" | ...
}

// Conflict is an existing tag whose value disagrees with the desired value.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// DesiredTags computes the mandated tag set for an event:
//   - environment: from the account->env mapping (required; unmapped account
//     is a non-retryable ConfigError)
//   - createdby: derived from the caller, stable across assumed-role sessions
//   - managedby: request-supplied tag, else the configured default (required)
//
// Request-supplied tags that collide with a mandated key but differ are
// treated as conflicts at apply time (never overwritten).
func (c *Config) DesiredTags(ev *event.Event) (map[string]string, error) {
	env, err := c.EnvironmentForAccount(ev.AccountID)
	if err != nil {
		return nil, err
	}
	if ev.CallerName == "" {
		return nil, &UnattributableError{AccountID: ev.AccountID, EventName: ev.EventName}
	}
	desired := map[string]string{
		RequiredTagEnv:       env,
		RequiredTagCreatedBy: ev.CallerName,
		RequiredTagManagedBy: c.ManagedByDefault,
	}
	// A managedby supplied by the creator wins over the default, but only if
	// it is a real value; environment/createdby always come from the pipeline
	// so they cannot be forged by request parameters.
	for _, t := range ev.RawTags {
		if t.Key == RequiredTagManagedBy && t.Value != "" {
			desired[RequiredTagManagedBy] = t.Value
		}
	}
	if desired[RequiredTagManagedBy] == "" {
		return nil, &ConfigError{Msg: "managedby could not be resolved (no request tag, no " + EnvManagedByDefault + ")"}
	}
	return desired, nil
}

// UnattributableError means the event's caller cannot be attributed to a
// principal (e.g. an AWS service). Non-retryable; the resource is skipped.
type UnattributableError struct {
	AccountID string
	EventName string
}

func (e *UnattributableError) Error() string {
	return "cannot attribute caller for " + e.EventName + " in account " + e.AccountID
}

// Plan compares desired tags against existing tags for one resource.
func Plan(resourceID string, desired, existing map[string]string) PlanOutcome {
	out := PlanOutcome{ResourceID: resourceID, Add: map[string]string{}}
	if existing[AutoScalingGroupTag] != "" {
		out.Skipped = true
		out.SkipCause = "autoscaling"
		return out
	}
	for k, dv := range desired {
		ev, ok := existing[k]
		if !ok {
			out.Add[k] = dv
			continue
		}
		if ev == dv {
			continue // already compliant, preserve
		}
		out.Conflicts = append(out.Conflicts, Conflict{Key: k, Existing: ev, Desired: dv})
	}
	if len(out.Add) == 0 {
		out.Skipped = true
		out.SkipCause = "already-compliant"
	}
	return out
}

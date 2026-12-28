// Package policy holds the configurable tag policy: which accounts map to
// which environment, which tags are mandatory, and the cross-account role
// allowlist used to reach resources outside the pipeline's home account.
package policy

import (
	"fmt"
	"sort"
	"strings"
)

// RequiredTagKeys are the tags every governed resource must carry.
var RequiredTagKeys = []string{"managedby", "createdby", "environment"}

// ASGGroupTag is the tag Auto Scaling applies to instances it manages; the
// pipeline never overwrites or fights it.
const ASGGroupTag = "aws:autoscaling:groupName"

// Config is the deployed tag policy. It is built from environment variables
// (see cmd/lambda) and validated at startup.
type Config struct {
	// EnvironmentByAccount maps a source AWS account ID to the environment
	// its resources belong to. Only dev/qa/prod environments are allowed.
	EnvironmentByAccount map[string]string

	// ManagedByValue is the value applied to the mandatory "managedby" tag.
	ManagedByValue string

	// AllowedEnvironments restricts environment values (default dev,qa,prod).
	AllowedEnvironments map[string]struct{}

	// CrossAccountRoleTemplate is the IAM role ARN assumed in foreign accounts
	// to tag their resources. %s is the account ID. Empty means the pipeline
	// only tags resources in accounts present in CrossAccountAllowlist with an
	// explicit ARN in CrossAccountRoleARNs.
	CrossAccountRoleTemplate string

	// CrossAccountRoleARNs optionally pins an explicit role ARN per account,
	// taking precedence over the template.
	CrossAccountRoleARNs map[string]string

	// CrossAccountAllowlist restricts which foreign accounts may be assumed.
	// The home account is always allowed.
	CrossAccountAllowlist map[string]struct{}

	// ExternalID is passed to sts:AssumeRole for cross-account roles.
	ExternalID string

	// DryRun defaults to true: log intended tag changes without calling AWS.
	DryRun bool

	// MaxConcurrency bounds in-flight resource tagging (default 5).
	MaxConcurrency int
}

// ErrInvalidConfig is returned by Validate.
type ErrInvalidConfig struct{ Reason string }

func (e *ErrInvalidConfig) Error() string { return "invalid policy config: " + e.Reason }

// DefaultAllowedEnvironments returns the standard dev/qa/prod set.
func DefaultAllowedEnvironments() map[string]struct{} {
	return map[string]struct{}{"dev": {}, "qa": {}, "prod": {}}
}

// Validate rejects configs that could silently mis-tag resources.
func (c *Config) Validate() error {
	if len(c.EnvironmentByAccount) == 0 {
		return &ErrInvalidConfig{Reason: "no account-to-environment mappings configured"}
	}
	for acct, env := range c.EnvironmentByAccount {
		if acct == "" {
			return &ErrInvalidConfig{Reason: "empty account ID in environment mapping"}
		}
		if _, ok := c.AllowedEnvironments[env]; !ok {
			return &ErrInvalidConfig{Reason: fmt.Sprintf("environment %q for account %s not in allowed set", env, acct)}
		}
	}
	if strings.TrimSpace(c.ManagedByValue) == "" {
		return &ErrInvalidConfig{Reason: "managedby tag value is required"}
	}
	if c.MaxConcurrency <= 0 {
		return &ErrInvalidConfig{Reason: "max concurrency must be positive"}
	}
	if c.CrossAccountRoleTemplate == "" && len(c.CrossAccountRoleARNs) == 0 {
		return &ErrInvalidConfig{Reason: "no cross-account role configured"}
	}
	return nil
}

// EnvironmentForAccount resolves the environment for a source account.
// Unknown accounts are a policy violation, never a guess.
func (c *Config) EnvironmentForAccount(account string) (string, error) {
	env, ok := c.EnvironmentByAccount[account]
	if !ok {
		return "", fmt.Errorf("account %s has no environment mapping", account)
	}
	if _, ok := c.AllowedEnvironments[env]; !ok {
		return "", fmt.Errorf("environment %q for account %s not allowed", env, account)
	}
	return env, nil
}

// AccountAllowed reports whether the pipeline may assume roles in the account.
func (c *Config) AccountAllowed(account string) bool {
	if _, ok := c.CrossAccountAllowlist[account]; ok {
		return true
	}
	if _, ok := c.EnvironmentByAccount[account]; ok {
		return true // mapped accounts are implicitly governed
	}
	return false
}

// RoleARNForAccount returns the role ARN to assume for a foreign account.
func (c *Config) RoleARNForAccount(homeAccount, account string) (string, error) {
	if account == homeAccount {
		return "", nil // same account: no assume-role needed
	}
	if !c.AccountAllowed(account) {
		return "", fmt.Errorf("account %s is not in the cross-account allowlist", account)
	}
	if arn, ok := c.CrossAccountRoleARNs[account]; ok && arn != "" {
		return arn, nil
	}
	if c.CrossAccountRoleTemplate != "" {
		return fmt.Sprintf(c.CrossAccountRoleTemplate, account), nil
	}
	return "", fmt.Errorf("no cross-account role ARN configured for account %s", account)
}

// DesiredTags builds the mandatory tag set for an event. Values:
//
//	managedby   = configured managed-by value (org/process that owns tagging)
//	createdby   = derived caller identity (see internal/identity)
//	environment = resolved from the source account mapping
func (c *Config) DesiredTags(account, environment, createdBy string) map[string]string {
	return map[string]string{
		"managedby":   c.ManagedByValue,
		"createdby":   createdBy,
		"environment": environment,
	}
}

// SortedKeys returns required tag keys in stable order (deterministic logs).
func SortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

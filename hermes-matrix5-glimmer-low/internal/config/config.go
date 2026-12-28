package config

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Config is the Lambda configuration, supplied via environment variables.
type Config struct {
	// AccountEnvironments maps an AWS account ID to an environment name.
	// Only accounts present here are tagged; others are skipped.
	AccountEnvironments map[string]string `json:"account_environments"`
	// AllowedRoles lists role names (last ARN segment, e.g. "TaggingRole")
	// the Lambda may assume in source accounts. Empty = deny all cross-account.
	AllowedRoles []string `json:"allowed_roles"`
	// RoleName is the role to assume in source accounts.
	RoleName string `json:"role_name"`
	// ManagedBy is the value written for the managedby tag.
	ManagedBy string `json:"managedby"`
	// DryRun, when true, computes desired tags but performs no writes.
	DryRun bool `json:"dry_run"`
	// Concurrency bounds in-flight message processing. Fixed at 5.
	Concurrency int `json:"concurrency"`
}

const DefaultConcurrency = 5

// FromEnv parses the JSON config from an environment-variable value.
func FromEnv(raw string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if c.RoleName == "" {
		return Config{}, fmt.Errorf("role_name is required")
	}
	if c.ManagedBy == "" {
		c.ManagedBy = "tag-pipeline"
	}
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	if c.Concurrency > DefaultConcurrency {
		return Config{}, fmt.Errorf("concurrency %d exceeds bound %d", c.Concurrency, DefaultConcurrency)
	}
	for acct, env := range c.AccountEnvironments {
		if len(acct) != 12 {
			return Config{}, fmt.Errorf("account id %q is not 12 digits", acct)
		}
		if !strings.EqualFold(env, "dev") && !strings.EqualFold(env, "qa") && !strings.EqualFold(env, "prod") {
			return Config{}, fmt.Errorf("account %s has unsupported environment %q", acct, env)
		}
	}
	return c, nil
}

// EnvironmentFor returns the environment for an account, if configured.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.AccountEnvironments[accountID]
	if !ok {
		return "", false
	}
	return strings.ToLower(env), true
}

// RoleAllowed reports whether the given role name may be assumed.
func (c Config) RoleAllowed(roleName string) bool {
	for _, r := range c.AllowedRoles {
		if r == roleName {
			return true
		}
	}
	return false
}

// Package config loads the tag-compliance Lambda configuration from the
// environment. Configuration is deliberately explicit: dry-run defaults to
// true, environment is derived only from an operator-supplied account
// mapping (never guessed from a name or tag), and cross-account access is
// limited to an allowlist of role ARNs.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ValidEnvironments is the closed set of environment values.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Config is the runtime configuration of the Lambda.
type Config struct {
	// DryRun, when true, computes and logs the tags that would be applied
	// but never calls a tagging API. Default true.
	DryRun bool
	// ManagedBy is written as the "managedby" tag.
	ManagedBy string
	// ExecutionAccountID is the account running the Lambda. Events from
	// this account use the execution role directly; all others require an
	// allowlisted AssumeRole.
	ExecutionAccountID string
	// EnvByAccount maps a source (resource-owning) account ID to an
	// environment.
	EnvByAccount map[string]string
	// RoleByAccount maps a source account ID to the role ARN to assume in
	// that account. Accounts absent from this map (and not the execution
	// account) are refused.
	RoleByAccount map[string]string
}

// EnvironmentFor returns the configured environment for an account.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.EnvByAccount[accountID]
	return env, ok
}

// RoleFor returns the allowlisted role for an account.
func (c Config) RoleFor(accountID string) (string, bool) {
	role, ok := c.RoleByAccount[accountID]
	return role, ok
}

// NeedsAssumeRole reports whether the event's account differs from the
// execution account.
func (c Config) NeedsAssumeRole(accountID string) bool {
	return c.ExecutionAccountID != "" && accountID != "" && accountID != c.ExecutionAccountID
}

// ParseJSONMap decodes a JSON object of string->string, tolerating empty
// input (returns an empty, non-nil map).
func ParseJSONMap(raw string) (map[string]string, error) {
	out := map[string]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("invalid JSON map: %w", err)
	}
	return out, nil
}

// FromEnv builds a Config from the process environment. DRY_RUN defaults to
// true when unset; any other value is parsed as a boolean.
func FromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{EnvByAccount: map[string]string{}, RoleByAccount: map[string]string{}}

	rawDry := strings.TrimSpace(getenv("DRY_RUN"))
	if rawDry == "" {
		cfg.DryRun = true
	} else {
		v, err := strconv.ParseBool(rawDry)
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN=%q: %w", rawDry, err)
		}
		cfg.DryRun = v
	}

	cfg.ManagedBy = strings.TrimSpace(getenv("MANAGED_BY"))
	cfg.ExecutionAccountID = strings.TrimSpace(getenv("EXECUTION_ACCOUNT_ID"))

	envBy, err := ParseJSONMap(getenv("ENVIRONMENT_ACCOUNT_MAPPINGS"))
	if err != nil {
		return Config{}, fmt.Errorf("ENVIRONMENT_ACCOUNT_MAPPINGS: %w", err)
	}
	for acct, env := range envBy {
		if !ValidEnvironments[env] {
			return Config{}, fmt.Errorf("ENVIRONMENT_ACCOUNT_MAPPINGS: account %s maps to invalid environment %q", acct, env)
		}
		if strings.TrimSpace(acct) == "" {
			return Config{}, fmt.Errorf("ENVIRONMENT_ACCOUNT_MAPPINGS: empty account ID")
		}
	}
	cfg.EnvByAccount = envBy

	roles, err := ParseJSONMap(getenv("ROLE_ACCOUNT_MAPPINGS"))
	if err != nil {
		return Config{}, fmt.Errorf("ROLE_ACCOUNT_MAPPINGS: %w", err)
	}
	cfg.RoleByAccount = roles

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks invariants the handler relies on. ManagedBy is required
// because the handler must write a managedby tag; refusing to run without
// it is safer than tagging with an empty value.
func (c Config) Validate() error {
	if c.ManagedBy == "" {
		return fmt.Errorf("MANAGED_BY is required")
	}
	for acct, env := range c.EnvByAccount {
		if !ValidEnvironments[env] {
			return fmt.Errorf("account %s: invalid environment %q", acct, env)
		}
	}
	for acct, role := range c.RoleByAccount {
		if !strings.HasPrefix(role, "arn:aws:iam::") || !strings.Contains(role, ":role/") {
			return fmt.Errorf("account %s: role %q is not an IAM role ARN", acct, role)
		}
	}
	return nil
}

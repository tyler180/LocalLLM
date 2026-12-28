// Package config holds the Lambda's runtime configuration.
//
// Configuration is supplied through environment variables (set by Terraform):
//
//	DRY_RUN=true|false            (default: true — never mutate by default)
//	MANAGEDBY=<string>            (default: "tag-compliance")
//	ACCOUNT_ENV_MAP=<JSON object> account ID -> "dev"|"qa"|"prod"
//	CROSS_ACCOUNT_ROLES=<JSON>    account ID -> role ARN to assume
//	MAX_CONCURRENCY=<int>         (default: 5, clamped to [1,10])
//
// An account that is missing from ACCOUNT_ENV_MAP is never tagged: the
// environment cannot be determined, so tagging would be a guess. An account
// that is missing from CROSS_ACCOUNT_ROLES is likewise never tagged — the
// allowlist is the cross-account trust boundary.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

var validEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Config is immutable after Load.
type Config struct {
	DryRun              bool
	ManagedBy           string
	AccountEnvironments map[string]string
	CrossAccountRoles   map[string]string
	MaxConcurrency      int
}

// EnvironmentFor returns the mapped environment and whether the account is mapped.
func (c Config) EnvironmentFor(account string) (string, bool) {
	if c.AccountEnvironments == nil {
		return "", false
	}
	env, ok := c.AccountEnvironments[account]
	return env, ok
}

// RoleFor returns the allowlisted role ARN and whether the account is allowlisted.
func (c Config) RoleFor(account string) (string, bool) {
	if c.CrossAccountRoles == nil {
		return "", false
	}
	arn, ok := c.CrossAccountRoles[account]
	return arn, ok
}

// Load reads configuration from the process environment.
func Load() (Config, error) {
	get := os.Getenv
	return LoadFrom(get)
}

// LoadFrom reads configuration via the supplied getter (testable).
func LoadFrom(get func(string) string) (Config, error) {
	cfg := Config{
		DryRun:              true, // dry-run by default
		ManagedBy:           "tag-compliance",
		AccountEnvironments: map[string]string{},
		CrossAccountRoles:   map[string]string{},
		MaxConcurrency:      5,
	}
	if v := strings.TrimSpace(get("DRY_RUN")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN=%q: %w", v, err)
		}
		cfg.DryRun = b
	}
	if v := strings.TrimSpace(get("MANAGEDBY")); v != "" {
		cfg.ManagedBy = v
	}
	if v := strings.TrimSpace(get("ACCOUNT_ENV_MAP")); v != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return Config{}, fmt.Errorf("ACCOUNT_ENV_MAP: %w", err)
		}
		for acct, env := range m {
			if !isAccountID(acct) {
				return Config{}, fmt.Errorf("ACCOUNT_ENV_MAP: invalid account id %q", acct)
			}
			if !validEnvironments[env] {
				return Config{}, fmt.Errorf("ACCOUNT_ENV_MAP: account %s has invalid environment %q (want dev|qa|prod)", acct, env)
			}
			cfg.AccountEnvironments[acct] = env
		}
	}
	if v := strings.TrimSpace(get("CROSS_ACCOUNT_ROLES")); v != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return Config{}, fmt.Errorf("CROSS_ACCOUNT_ROLES: %w", err)
		}
		for acct, arn := range m {
			if !isAccountID(acct) {
				return Config{}, fmt.Errorf("CROSS_ACCOUNT_ROLES: invalid account id %q", acct)
			}
			if !strings.HasPrefix(arn, "arn:aws:iam::"+acct+":role/") {
				return Config{}, fmt.Errorf("CROSS_ACCOUNT_ROLES: role %q does not belong to account %s", arn, acct)
			}
			cfg.CrossAccountRoles[acct] = arn
		}
	}
	if v := strings.TrimSpace(get("MAX_CONCURRENCY")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("MAX_CONCURRENCY=%q: %w", v, err)
		}
		if n < 1 {
			n = 1
		}
		if n > 10 {
			n = 10
		}
		cfg.MaxConcurrency = n
	}
	return cfg, nil
}

func isAccountID(s string) bool {
	if len(s) != 12 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

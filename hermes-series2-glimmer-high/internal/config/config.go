// Package config loads the Lambda's runtime configuration from the
// environment. No AWS credentials are ever read here; the SDK credential
// chain is used only by the real tagger, and only when a tag operation
// actually runs. Tests use fakes and never touch AWS.
package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Config is the parsed, validated configuration for one Lambda invocation
// process. Environment and role mappings are JSON objects keyed by AWS
// account ID, e.g. {"123456789012":"prod"} and
// {"123456789012":"arn:aws:iam::123456789012:role/tag-compliance"}.
type Config struct {
	DryRun               bool
	ManagedBy            string
	EnvironmentByAccount map[string]string
	RoleByAccount        map[string]string
	// OwnAccountID, when set, is the account the Lambda itself runs in.
	// Tagging that account does not require AssumeRole.
	OwnAccountID string
	MaxRetries   int
	// MaxConcurrency bounds in-flight messages handled by one invocation.
	MaxConcurrency int
}

// LoadFromEnv reads configuration from getenv. dry-run defaults to true:
// a deployment must explicitly opt out with DRY_RUN=false.
func LoadFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		DryRun:               true,
		ManagedBy:            "tag-compliance",
		MaxRetries:           3,
		MaxConcurrency:       5,
		EnvironmentByAccount: map[string]string{},
		RoleByAccount:        map[string]string{},
	}
	if v := getenv("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	if v := getenv("TAG_MANAGED_BY"); v != "" {
		cfg.ManagedBy = v
	}
	if v := getenv("TAG_OWN_ACCOUNT_ID"); v != "" {
		cfg.OwnAccountID = v
	}
	if v := getenv("TAG_MAX_RETRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Config{}, fmt.Errorf("TAG_MAX_RETRIES: invalid value %q", v)
		}
		cfg.MaxRetries = n
	}
	if v := getenv("TAG_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Config{}, fmt.Errorf("TAG_MAX_CONCURRENCY: invalid value %q", v)
		}
		cfg.MaxConcurrency = n
	}
	if v := getenv("TAG_ENVIRONMENT_BY_ACCOUNT"); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.EnvironmentByAccount); err != nil {
			return Config{}, fmt.Errorf("TAG_ENVIRONMENT_BY_ACCOUNT: %w", err)
		}
	}
	if v := getenv("TAG_ROLE_BY_ACCOUNT"); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.RoleByAccount); err != nil {
			return Config{}, fmt.Errorf("TAG_ROLE_BY_ACCOUNT: %w", err)
		}
	}
	for acct, env := range cfg.EnvironmentByAccount {
		switch env {
		case "dev", "qa", "prod":
		default:
			return Config{}, fmt.Errorf("TAG_ENVIRONMENT_BY_ACCOUNT: account %s has unsupported environment %q", acct, env)
		}
		if !isAccountID(acct) {
			return Config{}, fmt.Errorf("TAG_ENVIRONMENT_BY_ACCOUNT: invalid account key %q", acct)
		}
	}
	for acct, role := range cfg.RoleByAccount {
		if !isAccountID(acct) {
			return Config{}, fmt.Errorf("TAG_ROLE_BY_ACCOUNT: invalid account key %q", acct)
		}
		if !strings.HasPrefix(role, "arn:") {
			return Config{}, fmt.Errorf("TAG_ROLE_BY_ACCOUNT: role for %s is not an ARN: %q", acct, role)
		}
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

// EnvironmentFor returns the configured environment for an account, if any.
func (c Config) EnvironmentFor(account string) (string, bool) {
	env, ok := c.EnvironmentByAccount[account]
	return env, ok
}

// RoleFor returns the allowlisted cross-account role ARN for an account, if any.
func (c Config) RoleFor(account string) (string, bool) {
	role, ok := c.RoleByAccount[account]
	return role, ok
}

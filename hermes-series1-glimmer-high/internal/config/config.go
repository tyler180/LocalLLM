// Package config loads and validates Lambda configuration from environment
// variables. It is pure and offline-testable: Load takes a getenv function.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Valid environments.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

type Config struct {
	DryRun         bool
	ManagedBy      string
	AccountEnv     map[string]string // account ID -> "dev"|"qa"|"prod"
	Allowed        map[string]bool   // accounts that may be assumed cross-account
	LocalAccount   string
	RoleName       string
	RoleTemplate   string // contains {account}; e.g. arn:aws:iam:{account}:role/{role}
	MaxConcurrency int
}

// RoleARNFor returns the cross-account role ARN for accountID.
func (c *Config) RoleARNFor(accountID string) string {
	arn := strings.ReplaceAll(c.RoleTemplate, "{account}", accountID)
	if c.RoleTemplate == "" {
		return fmt.Sprintf("arn:aws:iam:%s:role/%s", accountID, c.RoleName)
	}
	// If template used {role} placeholder, expand it too.
	arn = strings.ReplaceAll(arn, "{role}", c.RoleName)
	// If template contains neither placeholder but is a plain prefix form,
	// it was already expanded above via {account}. Fall through.
	return arn
}

// EnvironmentFor returns the configured environment for an account.
func (c *Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.AccountEnv[accountID]
	return env, ok
}

// IsAllowed reports whether accountID may be tagged cross-account.
func (c *Config) IsAllowed(accountID string) bool {
	if accountID == c.LocalAccount {
		return true
	}
	return c.Allowed[accountID]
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

// Load parses configuration from getenv. ACCOUNT_ENV_MAPPINGS and
// LOCAL_ACCOUNT_ID are required; other values have safe defaults. Dry-run
// defaults to true so a misconfiguration cannot write tags.
func Load(getenv func(string) string) (*Config, error) {
	cfg := &Config{
		DryRun:         true,
		ManagedBy:      "tag-compliance",
		AccountEnv:     map[string]string{},
		Allowed:        map[string]bool{},
		RoleName:       "TagComplianceRole",
		RoleTemplate:   "arn:aws:iam:{account}:role/{role}",
		MaxConcurrency: 5,
	}

	if v := strings.TrimSpace(getenv("DRY_RUN")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	if v := strings.TrimSpace(getenv("MANAGED_BY")); v != "" {
		cfg.ManagedBy = v
	}
	if v := strings.TrimSpace(getenv("LOCAL_ACCOUNT_ID")); v != "" {
		if !isAccountID(v) {
			return nil, errors.New("LOCAL_ACCOUNT_ID must be a 12-digit account ID")
		}
		cfg.LocalAccount = v
	} else if v := strings.TrimSpace(getenv("AWS_ACCOUNT_ID")); v != "" {
		if !isAccountID(v) {
			return nil, errors.New("AWS_ACCOUNT_ID must be a 12-digit account ID")
		}
		cfg.LocalAccount = v
	} else {
		return nil, errors.New("LOCAL_ACCOUNT_ID is required")
	}

	raw := strings.TrimSpace(getenv("ACCOUNT_ENV_MAPPINGS"))
	if raw == "" {
		return nil, errors.New("ACCOUNT_ENV_MAPPINGS is required (JSON object account->dev|qa|prod)")
	}
	if err := json.Unmarshal([]byte(raw), &cfg.AccountEnv); err != nil {
		return nil, fmt.Errorf("ACCOUNT_ENV_MAPPINGS: %w", err)
	}
	if len(cfg.AccountEnv) == 0 {
		return nil, errors.New("ACCOUNT_ENV_MAPPINGS must not be empty")
	}
	for acct, env := range cfg.AccountEnv {
		if !isAccountID(acct) {
			return nil, fmt.Errorf("ACCOUNT_ENV_MAPPINGS: invalid account ID %q", acct)
		}
		if !ValidEnvironments[env] {
			return nil, fmt.Errorf("ACCOUNT_ENV_MAPPINGS: account %s has invalid environment %q", acct, env)
		}
	}

	// ALLOWED_ACCOUNTS: JSON array. Default to every mapped account.
	if raw := strings.TrimSpace(getenv("ALLOWED_ACCOUNTS")); raw != "" {
		var list []string
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("ALLOWED_ACCOUNTS: %w", err)
		}
		for _, a := range list {
			if !isAccountID(a) {
				return nil, fmt.Errorf("ALLOWED_ACCOUNTS: invalid account ID %q", a)
			}
			cfg.Allowed[a] = true
		}
	} else {
		for a := range cfg.AccountEnv {
			cfg.Allowed[a] = true
		}
	}

	if v := strings.TrimSpace(getenv("CROSS_ACCOUNT_ROLE_NAME")); v != "" {
		cfg.RoleName = v
	}
	if v := strings.TrimSpace(getenv("CROSS_ACCOUNT_ROLE_ARN_TEMPLATE")); v != "" {
		if !strings.Contains(v, "{account}") {
			return nil, errors.New("CROSS_ACCOUNT_ROLE_ARN_TEMPLATE must contain {account}")
		}
		cfg.RoleTemplate = v
	}
	if v := strings.TrimSpace(getenv("MAX_CONCURRENCY")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("MAX_CONCURRENCY: %w", err)
		}
		if n < 1 || n > 5 {
			return nil, fmt.Errorf("MAX_CONCURRENCY must be between 1 and 5, got %d", n)
		}
		cfg.MaxConcurrency = n
	}
	return cfg, nil
}

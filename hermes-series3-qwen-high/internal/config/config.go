// Package config loads and validates pipeline configuration from environment
// variables. All configuration is supplied via the Lambda environment; no
// AWS API calls are made at load time.
package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ValidEnvironment is the set of allowed environment tag values.
var ValidEnvironment = map[string]bool{"dev": true, "qa": true, "prod": true}

// Config is the fully resolved pipeline configuration.
type Config struct {
	// OwnAccountID is the account the pipeline itself runs in. Events from
	// this account are handled with the base credentials.
	OwnAccountID string

	// AccountEnvironments maps AWS account IDs to their enforced
	// environment tag value (dev, qa or prod).
	AccountEnvironments map[string]string

	// CrossAccountRoles is the allowlist of member accounts and the IAM role
	// ARN the pipeline may assume in each of them. Accounts absent from this
	// map (and from OwnAccountID) are rejected.
	CrossAccountRoles map[string]string

	// ManagedBy is the value applied to the required "managedby" tag.
	ManagedBy string

	// DryRun logs planned tag operations without calling AWS write APIs.
	// Defaults to true.
	DryRun bool

	// MaxConcurrency bounds the number of messages processed in parallel.
	MaxConcurrency int

	// MaxRetries is the number of attempts for throttled AWS calls.
	MaxRetries int

	// RetryBaseDelay is the base delay for exponential backoff.
	RetryBaseDelay time.Duration

	// LogLevel is one of debug, info, warn, error.
	LogLevel string
}

// LoadFromEnv builds a Config from an environment lookup function. The
// caller passes os.Getenv in production; tests pass a stub.
func LoadFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		OwnAccountID:        strings.TrimSpace(getenv("OWN_ACCOUNT_ID")),
		ManagedBy:           strings.TrimSpace(getenv("MANAGED_BY")),
		DryRun:              true,
		MaxConcurrency:      5,
		MaxRetries:          4,
		RetryBaseDelay:      200 * time.Millisecond,
		LogLevel:            "info",
		AccountEnvironments: map[string]string{},
		CrossAccountRoles:   map[string]string{},
	}

	if cfg.ManagedBy == "" {
		cfg.ManagedBy = "platform-team"
	}

	if v := strings.TrimSpace(getenv("DRY_RUN")); v != "" {
		switch strings.ToLower(v) {
		case "true", "1", "yes":
			cfg.DryRun = true
		case "false", "0", "no":
			cfg.DryRun = false
		default:
			return cfg, fmt.Errorf("config: DRY_RUN must be a boolean, got %q", v)
		}
	}

	if v := strings.TrimSpace(getenv("MAX_CONCURRENCY")); v != "" {
		n, err := parseInt(v)
		if err != nil {
			return cfg, fmt.Errorf("config: MAX_CONCURRENCY: %w", err)
		}
		if n < 1 || n > 50 {
			return cfg, fmt.Errorf("config: MAX_CONCURRENCY must be between 1 and 50, got %d", n)
		}
		cfg.MaxConcurrency = n
	}

	if v := strings.TrimSpace(getenv("MAX_RETRIES")); v != "" {
		n, err := parseInt(v)
		if err != nil {
			return cfg, fmt.Errorf("config: MAX_RETRIES: %w", err)
		}
		if n < 1 || n > 10 {
			return cfg, fmt.Errorf("config: MAX_RETRIES must be between 1 and 10, got %d", n)
		}
		cfg.MaxRetries = n
	}

	if v := strings.TrimSpace(getenv("RETRY_BASE_DELAY_MS")); v != "" {
		ms, err := parseInt(v)
		if err != nil {
			return cfg, fmt.Errorf("config: RETRY_BASE_DELAY_MS: %w", err)
		}
		if ms < 0 || ms > 10000 {
			return cfg, fmt.Errorf("config: RETRY_BASE_DELAY_MS must be between 0 and 10000, got %d", ms)
		}
		cfg.RetryBaseDelay = time.Duration(ms) * time.Millisecond
	}

	if v := strings.TrimSpace(getenv("LOG_LEVEL")); v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}

	if v := strings.TrimSpace(getenv("ACCOUNT_ENVIRONMENTS_JSON")); v != "" {
		m := map[string]string{}
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return cfg, fmt.Errorf("config: ACCOUNT_ENVIRONMENTS_JSON: %w", err)
		}
		for acct, env := range m {
			if !ValidEnvironment[env] {
				return cfg, fmt.Errorf("config: account %s has invalid environment %q (want dev|qa|prod)", acct, env)
			}
			cfg.AccountEnvironments[acct] = env
		}
	}

	if v := strings.TrimSpace(getenv("CROSS_ACCOUNT_ROLES_JSON")); v != "" {
		m := map[string]string{}
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return cfg, fmt.Errorf("config: CROSS_ACCOUNT_ROLES_JSON: %w", err)
		}
		for acct, arn := range m {
			if !strings.HasPrefix(arn, "arn:aws:iam::") || !strings.Contains(arn, ":role/") {
				return cfg, fmt.Errorf("config: cross-account role for %s is not a role ARN: %q", acct, arn)
			}
			cfg.CrossAccountRoles[acct] = arn
		}
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks semantic invariants of the configuration.
func (c Config) Validate() error {
	if len(c.AccountEnvironments) == 0 {
		return fmt.Errorf("config: ACCOUNT_ENVIRONMENTS_JSON must define at least one account")
	}
	for acct := range c.AccountEnvironments {
		if !isAccountID(acct) {
			return fmt.Errorf("config: account id %q is not 12 digits", acct)
		}
	}
	if c.OwnAccountID != "" && !isAccountID(c.OwnAccountID) {
		return fmt.Errorf("config: OWN_ACCOUNT_ID %q is not 12 digits", c.OwnAccountID)
	}
	for acct, arn := range c.CrossAccountRoles {
		if !isAccountID(acct) {
			return fmt.Errorf("config: cross-account role key %q is not a 12-digit account id", acct)
		}
		if !strings.Contains(arn, ":"+acct+":") {
			return fmt.Errorf("config: role ARN %q does not belong to account %s", arn, acct)
		}
	}
	return nil
}

// EnvironmentFor returns the enforced environment tag value for an account.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.AccountEnvironments[accountID]
	return env, ok
}

// RoleARNFor returns the allowlisted cross-account role ARN for an account.
func (c Config) RoleARNFor(accountID string) (string, bool) {
	arn, ok := c.CrossAccountRoles[accountID]
	return arn, ok
}

func parseInt(s string) (int, error) {
	n := 0
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid integer %q", s)
		}
		n = n*10 + int(r-'0')
		if n > 1<<31-1 {
			return 0, fmt.Errorf("integer out of range %q", s)
		}
	}
	return n, nil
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

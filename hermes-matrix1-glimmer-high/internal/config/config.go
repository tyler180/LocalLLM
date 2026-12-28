// Package config holds the Lambda's runtime configuration: which account
// maps to which environment, which cross-account roles may be assumed, the
// managedby value, dry-run mode and retry/concurrency bounds. It is parsed
// from environment variables so the same binary can be deployed per
// environment without recompilation.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ValidEnvironments is the closed set enforced by the pipeline.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

const (
	DefaultMaxConcurrency = 5
	DefaultMaxAttempts    = 4 // 1 initial try + 3 retries
	DefaultBaseBackoffMS  = 100
)

// Config is validated before use. DryRun defaults to true: tagging is a
// side effect, so an operator must explicitly opt into enforcement.
type Config struct {
	DryRun              bool
	ManagedBy           string
	AccountEnvironments map[string]string // accountID -> "dev"|"qa"|"prod"
	TrustedRoles        map[string]string // accountID -> role ARN to assume
	MaxConcurrency      int
	MaxAttempts         int
	BaseBackoffMS       int
	// LoggerName is informational only.
	LoggerName string
}

func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.AccountEnvironments[accountID]
	return env, ok
}

func (c Config) RoleFor(accountID string) (string, bool) {
	role, ok := c.TrustedRoles[accountID]
	return role, ok
}

// Validate enforces the invariants the processor relies on.
func (c Config) Validate() error {
	if c.ManagedBy == "" {
		return errors.New("managedby is required")
	}
	if len(c.AccountEnvironments) == 0 {
		return errors.New("account environment mapping is required")
	}
	for acct, env := range c.AccountEnvironments {
		if !isAccountID(acct) {
			return fmt.Errorf("account environment mapping: invalid account id %q", acct)
		}
		if !ValidEnvironments[env] {
			return fmt.Errorf("account %s: invalid environment %q (want dev|qa|prod)", acct, env)
		}
	}
	for acct, role := range c.TrustedRoles {
		if !isAccountID(acct) {
			return fmt.Errorf("trusted roles: invalid account id %q", acct)
		}
		if !strings.HasPrefix(role, "arn:") || !strings.Contains(role, ":role/") {
			return fmt.Errorf("trusted roles: account %s has non-role ARN %q", acct, role)
		}
	}
	if c.MaxConcurrency < 1 || c.MaxConcurrency > 100 {
		return fmt.Errorf("max concurrency %d out of range", c.MaxConcurrency)
	}
	if c.MaxAttempts < 1 || c.MaxAttempts > 10 {
		return fmt.Errorf("max attempts %d out of range", c.MaxAttempts)
	}
	if c.BaseBackoffMS < 0 || c.BaseBackoffMS > 10000 {
		return fmt.Errorf("base backoff %dms out of range", c.BaseBackoffMS)
	}
	return nil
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

// FromEnv reads configuration from the process environment:
//
//	DryRun:               DRY_RUN (default "true")
//	ManagedBy:            MANAGED_BY (required)
//	AccountEnvironments:  ACCOUNT_ENVIRONMENTS, JSON object
//	TrustedRoles:         TRUSTED_ROLES, JSON object
//	MaxConcurrency:       MAX_CONCURRENCY (default 5)
//	MaxAttempts:          MAX_ATTEMPTS (default 4)
//	BaseBackoffMS:        BASE_BACKOFF_MS (default 100)
func FromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{
		DryRun:              true,
		MaxConcurrency:      DefaultMaxConcurrency,
		MaxAttempts:         DefaultMaxAttempts,
		BaseBackoffMS:       DefaultBaseBackoffMS,
		LoggerName:          "tag-compliance",
		AccountEnvironments: map[string]string{},
		TrustedRoles:        map[string]string{},
	}
	if v := getenv("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	cfg.ManagedBy = strings.TrimSpace(getenv("MANAGED_BY"))
	if v := getenv("ACCOUNT_ENVIRONMENTS"); v != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return Config{}, fmt.Errorf("ACCOUNT_ENVIRONMENTS: %w", err)
		}
		cfg.AccountEnvironments = m
	}
	if v := getenv("TRUSTED_ROLES"); v != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return Config{}, fmt.Errorf("TRUSTED_ROLES: %w", err)
		}
		cfg.TrustedRoles = m
	}
	if v := getenv("MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("MAX_CONCURRENCY: %w", err)
		}
		cfg.MaxConcurrency = n
	}
	if v := getenv("MAX_ATTEMPTS"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("MAX_ATTEMPTS: %w", err)
		}
		cfg.MaxAttempts = n
	}
	if v := getenv("BASE_BACKOFF_MS"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("BASE_BACKOFF_MS: %w", err)
		}
		cfg.BaseBackoffMS = n
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParseAccountEnvironments and ParseTrustedRoles are small helpers for
// tests and for callers that build Config in code.
func ParseAccountEnvironments(raw string) (map[string]string, error) {
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	return m, nil
}

func ParseTrustedRoles(raw string) (map[string]string, error) {
	return ParseAccountEnvironments(raw)
}

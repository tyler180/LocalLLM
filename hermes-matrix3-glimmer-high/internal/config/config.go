// Package config holds the operator configuration for tag compliance:
// account->environment mapping, allowlisted cross-account roles, the
// managedby value and dry-run mode. It is loaded from environment
// variables in production and constructed directly in tests.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var (
	accountIDRe = regexp.MustCompile(`^\d{12}$`)
	roleARNRe   = regexp.MustCompile(`^arn:aws:iam::(\d{12}):role/[A-Za-z0-9_+=,.@-]+$`)
)

// Config is the validated runtime configuration.
type Config struct {
	DryRun        bool
	ManagedBy     string
	Environments  map[string]string // account ID -> "dev"|"qa"|"prod"
	RoleARNs      map[string]string // account ID -> sts role ARN to assume
	MaxConcurrent int
}

// EnvironmentFor returns the environment for an account, or "" if unmapped.
func (c Config) EnvironmentFor(account string) string {
	if c.Environments == nil {
		return ""
	}
	return c.Environments[account]
}

// RoleARNFor returns the allowlisted role ARN for an account, or "".
func (c Config) RoleARNFor(account string) string {
	if c.RoleARNs == nil {
		return ""
	}
	return c.RoleARNs[account]
}

// Validate checks invariants that must hold before any tagging is attempted.
func (c *Config) Validate() error {
	if c.ManagedBy == "" {
		return fmt.Errorf("managedby is required")
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 5
	}
	if c.MaxConcurrent > 5 {
		// The pipeline is specified to bound concurrency to five.
		return fmt.Errorf("max_concurrent must be between 1 and 5, got %d", c.MaxConcurrent)
	}
	for acct, env := range c.Environments {
		if !accountIDRe.MatchString(acct) {
			return fmt.Errorf("environment mapping: invalid account ID %q", acct)
		}
		switch env {
		case "dev", "qa", "prod":
		default:
			return fmt.Errorf("environment mapping: account %s has unsupported environment %q", acct, env)
		}
	}
	for acct, arn := range c.RoleARNs {
		if !accountIDRe.MatchString(acct) {
			return fmt.Errorf("role mapping: invalid account ID %q", acct)
		}
		m := roleARNRe.FindStringSubmatch(arn)
		if m == nil {
			return fmt.Errorf("role mapping: account %s has invalid role ARN %q", acct, arn)
		}
		if m[1] != acct {
			return fmt.Errorf("role mapping: ARN %q belongs to account %s, not %s", arn, m[1], acct)
		}
	}
	return nil
}

// FromEnv builds a Config from environment variables.
//
//	DryRun:          DRY_RUN (default "true")
//	ManagedBy:       MANAGED_BY (default "tag-compliance")
//	Environments:    ACCOUNT_ENVIRONMENTS_JSON, e.g. {"111111111111":"dev"}
//	RoleARNs:        ROLE_ARNS_JSON, e.g. {"111111111111":"arn:aws:iam::111111111111:role/TagComplianceReadWrite"}
//	MaxConcurrent:   MAX_CONCURRENT (default 5, capped at 5)
func FromEnv() (Config, error) {
	cfg := Config{
		DryRun:        true,
		ManagedBy:     "tag-compliance",
		Environments:  map[string]string{},
		RoleARNs:      map[string]string{},
		MaxConcurrent: 5,
	}
	if v, ok := os.LookupEnv("DRY_RUN"); ok {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	if v := os.Getenv("MANAGED_BY"); v != "" {
		cfg.ManagedBy = v
	}
	if raw := os.Getenv("ACCOUNT_ENVIRONMENTS_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.Environments); err != nil {
			return Config{}, fmt.Errorf("ACCOUNT_ENVIRONMENTS_JSON: %w", err)
		}
	}
	if raw := os.Getenv("ROLE_ARNS_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.RoleARNs); err != nil {
			return Config{}, fmt.Errorf("ROLE_ARNS_JSON: %w", err)
		}
	}
	if v, ok := os.LookupEnv("MAX_CONCURRENT"); ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("MAX_CONCURRENT: %w", err)
		}
		cfg.MaxConcurrent = n
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

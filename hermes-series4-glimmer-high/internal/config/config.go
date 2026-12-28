// Package config holds the Lambda's static configuration, sourced from
// environment variables. All values are validated at startup; a bad
// configuration fails fast rather than silently mistagging resources.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ValidEnvironments is the closed set of environment values the pipeline
// will ever enforce. Anything else in an account mapping is a config error.
var ValidEnvironments = map[string]bool{
	"dev":  true,
	"qa":   true,
	"prod": true,
}

// Config is the runtime configuration of the tag-compliance Lambda.
type Config struct {
	// DryRun, when true, computes the tags that would be applied and logs
	// them, but never calls a tagging API. Default true: enabling writes
	// is an explicit opt-in.
	DryRun bool
	// ManagedBy is the value written to the "managedby" tag.
	ManagedBy string
	// HandlerAccountID is the account the Lambda runs in. Events from this
	// account use the Lambda's own credentials; events from any other
	// account require an allowlisted AssumeRole.
	HandlerAccountID string
	// EnvironmentByAccount maps a source account ID to its environment.
	EnvironmentByAccount map[string]string
	// RoleARNByAccount maps a source account ID to the only role ARN the
	// Lambda may assume in that account (the cross-account allowlist).
	RoleARNByAccount map[string]string
}

// FromEnv builds a Config from environment variables:
//
//	TAG_DRY_RUN            "true"/"false" (default "true")
//	TAG_MANAGEDBY          default "tag-compliance-pipeline"
//	TAG_HANDLER_ACCOUNT_ID required in production; empty means "unknown"
//	                       (every event is then treated as cross-account)
//	TAG_ENV_MAP            JSON object {"111122223333": "dev", ...}
//	TAG_ROLE_MAP           JSON object {"111122223333": "arn:aws:iam::111122223333:role/TagComplianceReader"}
func FromEnv() (Config, error) {
	cfg := Config{
		DryRun:               true,
		ManagedBy:            "tag-compliance-pipeline",
		EnvironmentByAccount: map[string]string{},
		RoleARNByAccount:     map[string]string{},
	}
	if v, ok := os.LookupEnv("TAG_DRY_RUN"); ok {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("TAG_DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	if v, ok := os.LookupEnv("TAG_MANAGEDBY"); ok && strings.TrimSpace(v) != "" {
		cfg.ManagedBy = strings.TrimSpace(v)
	}
	cfg.HandlerAccountID = strings.TrimSpace(os.Getenv("TAG_HANDLER_ACCOUNT_ID"))
	if v, ok := os.LookupEnv("TAG_ENV_MAP"); ok && strings.TrimSpace(v) != "" {
		if err := json.Unmarshal([]byte(v), &cfg.EnvironmentByAccount); err != nil {
			return Config{}, fmt.Errorf("TAG_ENV_MAP: %w", err)
		}
	}
	if v, ok := os.LookupEnv("TAG_ROLE_MAP"); ok && strings.TrimSpace(v) != "" {
		if err := json.Unmarshal([]byte(v), &cfg.RoleARNByAccount); err != nil {
			return Config{}, fmt.Errorf("TAG_ROLE_MAP: %w", err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate enforces the invariants the tagging logic relies on.
func (c Config) Validate() error {
	if c.ManagedBy == "" {
		return errors.New("managedby must not be empty")
	}
	for acct, env := range c.EnvironmentByAccount {
		if !isAccountID(acct) {
			return fmt.Errorf("environment mapping: invalid account ID %q", acct)
		}
		if !ValidEnvironments[env] {
			return fmt.Errorf("environment mapping: account %s has invalid environment %q (want dev, qa or prod)", acct, env)
		}
	}
	for acct, arn := range c.RoleARNByAccount {
		if !isAccountID(acct) {
			return fmt.Errorf("role mapping: invalid account ID %q", acct)
		}
		if !strings.HasPrefix(arn, "arn:aws:iam::"+acct+":role/") {
			return fmt.Errorf("role mapping: account %s role ARN %q is not an IAM role ARN in that account", acct, arn)
		}
	}
	return nil
}

// EnvironmentFor returns the enforced environment for an account, if mapped.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.EnvironmentByAccount[accountID]
	return env, ok
}

// RoleFor returns the allowlisted role ARN for an account, if any.
func (c Config) RoleFor(accountID string) (string, bool) {
	arn, ok := c.RoleARNByAccount[accountID]
	return arn, ok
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

// Package config loads and validates Lambda configuration from environment
// variables. Dry-run defaults to true: a deployment must explicitly opt in
// to writing tags by setting DRY_RUN=false.
package config

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Allowed environments, per the account-mapping contract.
var AllowedEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

var accountIDRe = regexp.MustCompile(`^\d{12}$`)

type Config struct {
	DryRun bool
	// AccountEnv maps a 12-digit AWS account ID to dev, qa, or prod.
	// It doubles as the cross-account allowlist: accounts absent from
	// this map are never assumed or tagged.
	AccountEnv map[string]string
	// RoleARN maps an account ID to the STS role ARN to assume in that
	// account. Entries may be omitted when a single RoleName is used.
	RoleARN map[string]string
	// RoleName is the fallback role name: arn:aws:sts::<acct>:role/<RoleName>.
	RoleName string
	// ManagedBy is the value written for the managedby tag when absent.
	ManagedBy string
	// MaxConcurrency bounds in-handler record processing (default 5).
	MaxConcurrency int
	// MaxAttempts bounds retries of a single AWS API call.
	MaxAttempts int
	// RetryBaseDelayMS is the base for exponential backoff with jitter.
	RetryBaseDelayMS int
	// AssumeRoleDurationSeconds is passed to STS AssumeRole.
	AssumeRoleDurationSeconds int
}

// RoleARNFor resolves the role ARN for an account, validating that it
// belongs to that account. Accounts not in AccountEnv are rejected.
func (c Config) RoleARNFor(accountID string) (string, error) {
	if _, ok := c.AccountEnv[accountID]; !ok {
		return "", fmt.Errorf("account %s is not in the allowlisted account/env mapping", accountID)
	}
	if arn, ok := c.RoleARN[accountID]; ok {
		if err := validateRoleARN(arn, accountID); err != nil {
			return "", err
		}
		return arn, nil
	}
	if c.RoleName == "" {
		return "", fmt.Errorf("no role ARN configured for account %s and no fallback role name", accountID)
	}
	return fmt.Sprintf("arn:aws:sts::%s:role/%s", accountID, c.RoleName), nil
}

func validateRoleARN(arn, accountID string) error {
	parts := strings.Split(arn, ":")
	if len(parts) != 6 || parts[0] != "arn" || parts[1] != "aws" || parts[2] != "sts" || parts[3] != "" {
		return fmt.Errorf("invalid role ARN %q for account %s", arn, accountID)
	}
	if parts[4] != accountID {
		return fmt.Errorf("role ARN %q belongs to account %s, not %s", arn, parts[4], accountID)
	}
	res := parts[5]
	if !strings.HasPrefix(res, "role/") && !strings.HasPrefix(res, "assumed-role/") {
		return fmt.Errorf("role ARN %q is not a role or assumed-role ARN", arn)
	}
	return nil
}

// FromEnv builds a Config from an environment lookup function, so tests can
// supply a synthetic environment without touching the process environment.
func FromEnv(get func(string) string) (Config, error) {
	cfg := Config{
		DryRun:                    true,
		AccountEnv:                map[string]string{},
		RoleARN:                   map[string]string{},
		RoleName:                  "TagComplianceRole",
		ManagedBy:                 "tag-compliance",
		MaxConcurrency:            5,
		MaxAttempts:               4,
		RetryBaseDelayMS:          100,
		AssumeRoleDurationSeconds: 3600,
	}
	if v := get("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN=%q: %w", v, err)
		}
		cfg.DryRun = b
	}
	raw := get("ACCOUNT_ENV_MAPPING")
	if raw == "" {
		return Config{}, fmt.Errorf("ACCOUNT_ENV_MAPPING is required (JSON object: account ID -> dev|qa|prod)")
	}
	if err := json.Unmarshal([]byte(raw), &cfg.AccountEnv); err != nil {
		return Config{}, fmt.Errorf("ACCOUNT_ENV_MAPPING: %w", err)
	}
	if len(cfg.AccountEnv) == 0 {
		return Config{}, fmt.Errorf("ACCOUNT_ENV_MAPPING must not be empty")
	}
	for acct, env := range cfg.AccountEnv {
		if !accountIDRe.MatchString(acct) {
			return Config{}, fmt.Errorf("ACCOUNT_ENV_MAPPING key %q is not a 12-digit account ID", acct)
		}
		if !AllowedEnvironments[env] {
			return Config{}, fmt.Errorf("ACCOUNT_ENV_MAPPING[%s]=%q: environment must be dev, qa, or prod", acct, env)
		}
	}
	if v := get("ROLE_ARN_MAPPING"); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.RoleARN); err != nil {
			return Config{}, fmt.Errorf("ROLE_ARN_MAPPING: %w", err)
		}
		for acct, arn := range cfg.RoleARN {
			if !accountIDRe.MatchString(acct) {
				return Config{}, fmt.Errorf("ROLE_ARN_MAPPING key %q is not a 12-digit account ID", acct)
			}
			if _, ok := cfg.AccountEnv[acct]; !ok {
				return Config{}, fmt.Errorf("ROLE_ARN_MAPPING[%s] is not in ACCOUNT_ENV_MAPPING; refusing to assume roles in unmapped accounts", acct)
			}
			if err := validateRoleARN(arn, acct); err != nil {
				return Config{}, err
			}
		}
	}
	if v := get("ROLE_NAME"); v != "" {
		cfg.RoleName = v
	}
	if v := get("MANAGEDBY"); v != "" {
		cfg.ManagedBy = v
	}
	if err := setInt(get, "MAX_CONCURRENCY", &cfg.MaxConcurrency); err != nil {
		return Config{}, err
	}
	if cfg.MaxConcurrency < 1 || cfg.MaxConcurrency > 100 {
		return Config{}, fmt.Errorf("MAX_CONCURRENCY=%d out of range 1..100", cfg.MaxConcurrency)
	}
	if err := setInt(get, "MAX_ATTEMPTS", &cfg.MaxAttempts); err != nil {
		return Config{}, err
	}
	if cfg.MaxAttempts < 1 || cfg.MaxAttempts > 10 {
		return Config{}, fmt.Errorf("MAX_ATTEMPTS=%d out of range 1..10", cfg.MaxAttempts)
	}
	if err := setInt(get, "RETRY_BASE_DELAY_MS", &cfg.RetryBaseDelayMS); err != nil {
		return Config{}, err
	}
	if cfg.RetryBaseDelayMS < 0 {
		return Config{}, fmt.Errorf("RETRY_BASE_DELAY_MS=%d must be >= 0", cfg.RetryBaseDelayMS)
	}
	if err := setInt(get, "ASSUME_ROLE_DURATION_SECONDS", &cfg.AssumeRoleDurationSeconds); err != nil {
		return Config{}, err
	}
	if cfg.AssumeRoleDurationSeconds < 900 || cfg.AssumeRoleDurationSeconds > 43200 {
		return Config{}, fmt.Errorf("ASSUME_ROLE_DURATION_SECONDS=%d out of range 900..43200", cfg.AssumeRoleDurationSeconds)
	}
	return cfg, nil
}

func setInt(get func(string) string, key string, dst *int) error {
	v := get(key)
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fmt.Errorf("%s=%q: %w", key, v, err)
	}
	*dst = n
	return nil
}

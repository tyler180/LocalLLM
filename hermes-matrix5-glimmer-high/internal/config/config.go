// Package config holds the runtime configuration for the tag compliance
// Lambda. Configuration is supplied through environment variables set by
// Terraform; it is never read from AWS credentials or live APIs.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// ValidEnvironments is the closed set of environment values the pipeline
// enforces. Any other value in a mapping is a configuration error.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

var accountIDPattern = regexp.MustCompile(`^\d{12}$`)

// Config is the validated runtime configuration.
type Config struct {
	// DryRun, when true, evaluates compliance and logs what would be
	// applied but never calls a tagging API. Defaults to true.
	DryRun bool
	// ManagedBy is the value written to the "managedby" tag.
	ManagedBy string
	// ExecutionAccountID is the account running the Lambda. Resources in
	// this account are tagged with the execution role; resources in any
	// other account require an allowlisted assumed role.
	ExecutionAccountID string
	// AccountEnvironments maps a source (resource-owning) account ID to
	// the environment it belongs to.
	AccountEnvironments map[string]string
	// RoleByAccount maps a source account ID to the single IAM role ARN
	// the Lambda may assume in that account. This is the allowlist:
	// any account absent from the map, or any role other than the listed
	// one, is refused.
	RoleByAccount map[string]string
	// MaxConcurrency bounds how many SQS records are processed in
	// parallel within one invocation. Capped at 5.
	MaxConcurrency int
	// AllowedRegions, when non-empty, restricts tagging to these regions.
	AllowedRegions map[string]bool
	// AssumeRoleExternalID is passed to sts:AssumeRole when set.
	AssumeRoleExternalID string
}

// EnvironmentFor returns the enforced environment for an account.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	if c.AccountEnvironments == nil {
		return "", false
	}
	env, ok := c.AccountEnvironments[accountID]
	return env, ok
}

// RoleFor returns the allowlisted role ARN for an account.
func (c Config) RoleFor(accountID string) (string, bool) {
	if c.RoleByAccount == nil {
		return "", false
	}
	arn, ok := c.RoleByAccount[accountID]
	return arn, ok
}

// IsRoleAllowed reports whether arn is exactly the allowlisted role for
// the account. No pattern matching is used: only an exact match passes.
func (c Config) IsRoleAllowed(accountID, arn string) bool {
	want, ok := c.RoleByAccount[accountID]
	return ok && want == arn
}

// IsSameAccount reports whether accountID is the Lambda execution account.
func (c Config) IsSameAccount(accountID string) bool {
	return c.ExecutionAccountID != "" && accountID == c.ExecutionAccountID
}

func (c Config) IsRegionAllowed(region string) bool {
	if len(c.AllowedRegions) == 0 {
		return true
	}
	return c.AllowedRegions[region]
}

// Validate enforces the invariants the handler relies on.
func (c Config) Validate() error {
	if strings.TrimSpace(c.ManagedBy) == "" {
		return fmt.Errorf("managed_by must not be empty")
	}
	if c.MaxConcurrency < 1 || c.MaxConcurrency > 5 {
		return fmt.Errorf("max_concurrency must be between 1 and 5, got %d", c.MaxConcurrency)
	}
	for account, env := range c.AccountEnvironments {
		if !accountIDPattern.MatchString(account) {
			return fmt.Errorf("account_environments key %q is not a 12-digit account ID", account)
		}
		if !ValidEnvironments[env] {
			return fmt.Errorf("account %s maps to invalid environment %q (want dev, qa or prod)", account, env)
		}
	}
	for account, arn := range c.RoleByAccount {
		if !accountIDPattern.MatchString(account) {
			return fmt.Errorf("role_by_account key %q is not a 12-digit account ID", account)
		}
		if !strings.HasPrefix(arn, "arn:aws:iam::") || !strings.HasSuffix(arn, ":role/") && !containsRoleSuffix(arn) {
			return fmt.Errorf("role_by_account[%s] = %q is not an IAM role ARN", account, arn)
		}
		// The ARN's account must match the key, otherwise the Lambda would
		// assume a role in a different account than the one it is tagging.
		parts := strings.Split(arn, ":")
		if len(parts) < 6 || parts[4] != account {
			return fmt.Errorf("role_by_account[%s] = %q: ARN account does not match key", account, arn)
		}
	}
	if c.ExecutionAccountID != "" && !accountIDPattern.MatchString(c.ExecutionAccountID) {
		return fmt.Errorf("execution_account_id %q is not a 12-digit account ID", c.ExecutionAccountID)
	}
	return nil
}

func containsRoleSuffix(arn string) bool {
	return strings.Contains(arn, ":role/")
}

// LoadFromEnv reads configuration from the environment. DRY_RUN defaults
// to "true" so a misconfigured deploy is read-only until explicitly
// switched on.
func LoadFromEnv() (Config, error) {
	cfg := Config{
		DryRun:               true,
		ManagedBy:            "tag-compliance",
		MaxConcurrency:       5,
		AccountEnvironments:  map[string]string{},
		RoleByAccount:        map[string]string{},
		AllowedRegions:       map[string]bool{},
		ExecutionAccountID:   strings.TrimSpace(os.Getenv("EXECUTION_ACCOUNT_ID")),
		AssumeRoleExternalID: strings.TrimSpace(os.Getenv("ASSUME_ROLE_EXTERNAL_ID")),
	}
	if v := strings.TrimSpace(os.Getenv("DRY_RUN")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("DRY_RUN=%q: %w", v, err)
		}
		cfg.DryRun = b
	}
	if v := strings.TrimSpace(os.Getenv("MANAGED_BY")); v != "" {
		cfg.ManagedBy = v
	}
	if v := strings.TrimSpace(os.Getenv("MAX_CONCURRENCY")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("MAX_CONCURRENCY=%q: %w", v, err)
		}
		cfg.MaxConcurrency = n
	}
	if v := strings.TrimSpace(os.Getenv("ACCOUNT_ENVIRONMENTS")); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.AccountEnvironments); err != nil {
			return Config{}, fmt.Errorf("ACCOUNT_ENVIRONMENTS is not valid JSON: %w", err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("ROLE_BY_ACCOUNT")); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.RoleByAccount); err != nil {
			return Config{}, fmt.Errorf("ROLE_BY_ACCOUNT is not valid JSON: %w", err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("ALLOWED_REGIONS")); v != "" {
		for _, r := range strings.Split(v, ",") {
			if r = strings.TrimSpace(r); r != "" {
				cfg.AllowedRegions[r] = true
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

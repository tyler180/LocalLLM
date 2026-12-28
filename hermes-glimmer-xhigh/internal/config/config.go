// Package config loads and validates tag-compliance settings from the
// environment. The Lambda reads these values from its environment block
// (populated by Terraform); tests construct Config values directly.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	EnvDryRun           = "TAG_COMPLIANCE_DRY_RUN"
	EnvManagedBy        = "TAG_COMPLIANCE_MANAGED_BY"
	EnvAccountEnvs      = "TAG_COMPLIANCE_ACCOUNT_ENVIRONMENTS"
	EnvAllowedRoles     = "TAG_COMPLIANCE_ALLOWED_ROLE_ARNS"
	EnvCentralAccount   = "TAG_COMPLIANCE_CENTRAL_ACCOUNT_ID"
	EnvMaxConcurrency   = "TAG_COMPLIANCE_MAX_CONCURRENCY"
	EnvMaxAttempts      = "TAG_COMPLIANCE_MAX_ATTEMPTS"
	EnvInitialBackoff   = "TAG_COMPLIANCE_INITIAL_BACKOFF"
	EnvMaxBackoff       = "TAG_COMPLIANCE_MAX_BACKOFF"
	EnvSessionPrefix    = "TAG_COMPLIANCE_SESSION_PREFIX"
	EnvDefaultMaxConcur = 5
)

// ValidEnvironments is the closed set of environment values the pipeline
// will ever write. An account mapping to anything else is a config error.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Config is the validated runtime configuration.
type Config struct {
	// DryRun, when true (the default), computes the tags that would be
	// written and reports them, but never calls a tagging API.
	DryRun bool
	// ManagedBy is the value written for the managedby tag.
	ManagedBy string
	// AccountEnvironments maps a 12-digit AWS account ID to dev/qa/prod.
	AccountEnvironments map[string]string
	// AllowedRoles maps a source account ID to the single role ARN the
	// Lambda may assume in that account. Accounts absent from this map
	// are never assumed into; they are skipped with an error log.
	AllowedRoles map[string]string
	// CentralAccountID is the account running the Lambda. Same-account
	// resources are tagged with the Lambda's own credentials; any other
	// account requires an allowlisted role. Empty means "fail closed":
	// every account must have an allowlisted role.
	CentralAccountID string
	// MaxConcurrency bounds how many SQS records are processed in
	// parallel within one invocation. Default and documented bound: 5.
	MaxConcurrency int
	// MaxAttempts is the total number of tries (first attempt included)
	// for a retryable tagging call.
	MaxAttempts int
	// InitialBackoff and MaxBackoff bound exponential backoff with
	// full jitter between retries.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// SessionPrefix prefixes STS AssumeRole session names.
	SessionPrefix string
}

// LoadFromEnv reads configuration via the supplied getenv function, so
// tests can inject values without touching the process environment.
// Dry-run defaults to true: an operator must explicitly set
// TAG_COMPLIANCE_DRY_RUN=false to write tags.
func LoadFromEnv(getenv func(string) string) (*Config, error) {
	cfg := &Config{
		DryRun:              true,
		ManagedBy:           "tag-compliance",
		MaxConcurrency:      EnvDefaultMaxConcur,
		MaxAttempts:         4,
		InitialBackoff:      100 * time.Millisecond,
		MaxBackoff:          5 * time.Second,
		SessionPrefix:       "tag-compliance",
		AccountEnvironments: map[string]string{},
		AllowedRoles:        map[string]string{},
	}

	if v := strings.TrimSpace(getenv(EnvDryRun)); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvDryRun, err)
		}
		cfg.DryRun = b
	}
	if v := strings.TrimSpace(getenv(EnvManagedBy)); v != "" {
		cfg.ManagedBy = v
	}
	if v := strings.TrimSpace(getenv(EnvCentralAccount)); v != "" {
		cfg.CentralAccountID = v
	}
	if v := strings.TrimSpace(getenv(EnvSessionPrefix)); v != "" {
		cfg.SessionPrefix = v
	}
	if v := strings.TrimSpace(getenv(EnvAccountEnvs)); v != "" {
		m, err := parseStringMap(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvAccountEnvs, err)
		}
		cfg.AccountEnvironments = m
	}
	if v := strings.TrimSpace(getenv(EnvAllowedRoles)); v != "" {
		m, err := parseStringMap(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvAllowedRoles, err)
		}
		cfg.AllowedRoles = m
	}
	if v := strings.TrimSpace(getenv(EnvMaxConcurrency)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvMaxConcurrency, err)
		}
		cfg.MaxConcurrency = n
	}
	if v := strings.TrimSpace(getenv(EnvMaxAttempts)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvMaxAttempts, err)
		}
		cfg.MaxAttempts = n
	}
	if v := strings.TrimSpace(getenv(EnvInitialBackoff)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvInitialBackoff, err)
		}
		cfg.InitialBackoff = d
	}
	if v := strings.TrimSpace(getenv(EnvMaxBackoff)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvMaxBackoff, err)
		}
		cfg.MaxBackoff = d
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func parseStringMap(v string) (map[string]string, error) {
	var m map[string]string
	if err := json.Unmarshal([]byte(v), &m); err != nil {
		return nil, fmt.Errorf("expected JSON object mapping account ID to string: %w", err)
	}
	if m == nil {
		return nil, errors.New("expected a JSON object, got null")
	}
	return m, nil
}

// Validate checks every field. A bad config must fail fast at startup
// rather than silently skipping resources in production.
func (c *Config) Validate() error {
	if c.ManagedBy == "" {
		return errors.New("managedby must not be empty")
	}
	if len(c.AccountEnvironments) == 0 {
		return errors.New("account environment mapping must not be empty")
	}
	for account, env := range c.AccountEnvironments {
		if !isAccountID(account) {
			return fmt.Errorf("account environment mapping: invalid account ID %q", account)
		}
		if !ValidEnvironments[env] {
			return fmt.Errorf("account %s: invalid environment %q (want dev, qa, or prod)", account, env)
		}
	}
	for account, roleARN := range c.AllowedRoles {
		if !isAccountID(account) {
			return fmt.Errorf("allowed roles: invalid account ID %q", account)
		}
		if !isRoleARN(roleARN) {
			return fmt.Errorf("allowed roles: account %s has invalid role ARN %q", account, roleARN)
		}
	}
	if c.CentralAccountID != "" && !isAccountID(c.CentralAccountID) {
		return fmt.Errorf("central account ID %q is not a 12-digit account ID", c.CentralAccountID)
	}
	if c.MaxConcurrency < 1 || c.MaxConcurrency > 20 {
		return fmt.Errorf("max concurrency %d out of range [1, 20]", c.MaxConcurrency)
	}
	if c.MaxAttempts < 1 || c.MaxAttempts > 10 {
		return fmt.Errorf("max attempts %d out of range [1, 10]", c.MaxAttempts)
	}
	if c.InitialBackoff <= 0 || c.MaxBackoff <= 0 || c.MaxBackoff < c.InitialBackoff {
		return fmt.Errorf("backoff bounds invalid: initial %s, max %s", c.InitialBackoff, c.MaxBackoff)
	}
	if c.SessionPrefix == "" {
		return errors.New("session prefix must not be empty")
	}
	return nil
}

// EnvironmentFor returns the enforced environment for an account.
func (c *Config) EnvironmentFor(account string) (string, bool) {
	env, ok := c.AccountEnvironments[account]
	return env, ok
}

// RoleFor returns the allowlisted role ARN for an account, if any.
func (c *Config) RoleFor(account string) (string, bool) {
	arn, ok := c.AllowedRoles[account]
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

func isRoleARN(s string) bool {
	// arn:aws:sts::<12 digits>:role/<name> or role/<path>/<name>
	const prefix = "arn:aws:sts::"
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	rest := s[len(prefix):]
	parts := strings.SplitN(rest, ":", 2)
	if len(parts) != 2 || !isAccountID(parts[0]) {
		return false
	}
	return strings.HasPrefix(parts[1], "role/") && len(parts[1]) > len("role/")
}

// Load reads configuration from the real process environment.
func Load() (*Config, error) {
	return LoadFromEnv(os.Getenv)
}

// Package config loads and validates pipeline configuration from
// environment variables (the Lambda configuration surface).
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

// ConflictPolicy controls what happens when an existing tag value disagrees
// with the value the pipeline wants to enforce.
type ConflictPolicy string

const (
	// ConflictPreserve keeps the existing tag value and reports a conflict.
	ConflictPreserve ConflictPolicy = "preserve"
	// ConflictOverwrite replaces the existing tag value (still reported).
	ConflictOverwrite ConflictPolicy = "overwrite"
)

// ValidEnvironments is the set of environment values an account may map to.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Defaults applied when the corresponding environment variable is unset.
const (
	DefaultRoleName        = "tag-compliance-role"
	DefaultPartition       = "aws"
	DefaultMaxConcurrency  = 5
	DefaultMaxAttempts     = 3
	DefaultDedupTTL        = time.Hour
	DefaultDedupMaxEntries = 10000
	DefaultLogLevel        = "info"
)

// Config is the validated pipeline configuration.
type Config struct {
	// DryRun computes tag plans and logs them but never calls write APIs.
	// Defaults to true: the pipeline must be explicitly switched to enforce.
	DryRun bool
	// AccountEnvironments maps AWS account IDs to enforced environment values.
	AccountEnvironments map[string]string
	// AllowedRoleNames is the allowlist of cross-account role names the
	// pipeline may assume in member accounts.
	AllowedRoleNames []string
	// RoleName is the role assumed in each member account; it must appear in
	// AllowedRoleNames.
	RoleName string
	// ExternalID is an optional sts:ExternalId for role assumption.
	ExternalID string
	// DefaultManagedBy is the fallback managedby value when a resource is
	// created without one and no better source exists.
	DefaultManagedBy string
	// ConflictPolicy selects preserve/overwrite behavior for tag conflicts.
	ConflictPolicy ConflictPolicy
	// MaxConcurrency bounds the number of messages processed in parallel
	// within one invocation (default 5).
	MaxConcurrency int
	// MaxAttempts is the number of tries for retryable AWS API errors.
	MaxAttempts int
	// RetryBaseDelay / RetryMaxDelay bound the exponential backoff.
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
	// DedupTTL / DedupMaxEntries bound the in-memory duplicate cache.
	DedupTTL        time.Duration
	DedupMaxEntries int
	// LogLevel is debug|info|warn|error.
	LogLevel string
	// Partition builds resource ARNs (aws, aws-cn, aws-us-gov).
	Partition string
	// OwnAccountID, when set, lets the pipeline tag resources in its own
	// account without assuming a role.
	OwnAccountID string
	// ASGTagMarkers are tag keys whose presence marks a resource as managed by
	// Auto Scaling / Elastic Beanstalk; such events are skipped.
	ASGTagMarkers []string
}

// Load reads configuration from the environment and validates it.
//
//	TAG_DRY_RUN              "true"/"false" (default true)
//	TAG_ACCOUNTS             JSON object {"<account-id>": "dev|qa|prod", ...}
//	TAG_ALLOWED_ROLES         comma-separated cross-account role names
//	TAG_ROLE_NAME             role to assume in member accounts
//	TAG_EXTERNAL_ID           optional sts:ExternalId
//	TAG_DEFAULT_MANAGEDBY     fallback managedby value
//	TAG_CONFLICT_POLICY       preserve|overwrite (default preserve)
//	TAG_MAX_CONCURRENCY       parallel messages per invocation (default 5)
//	TAG_MAX_ATTEMPTS          API retry attempts (default 3)
//	TAG_DEDUP_TTL             Go duration for the dedupe cache TTL (default 1h)
//	TAG_DEDUP_MAX_ENTRIES     dedupe cache size bound (default 10000)
//	TAG_LOG_LEVEL             debug|info|warn|error
//	TAG_PARTITION             aws|aws-cn|aws-us-gov
//	TAG_OWN_ACCOUNT_ID        account the Lambda runs in
//	TAG_ASG_TAG_MARKERS       comma-separated skip-marker tag keys
func Load() (*Config, error) {
	cfg := &Config{
		DryRun:              true,
		AccountEnvironments: map[string]string{},
		AllowedRoleNames:    []string{DefaultRoleName},
		RoleName:            DefaultRoleName,
		ConflictPolicy:      ConflictPreserve,
		MaxConcurrency:      DefaultMaxConcurrency,
		MaxAttempts:         DefaultMaxAttempts,
		RetryBaseDelay:      100 * time.Millisecond,
		RetryMaxDelay:       2 * time.Second,
		DedupTTL:            DefaultDedupTTL,
		DedupMaxEntries:     DefaultDedupMaxEntries,
		LogLevel:            DefaultLogLevel,
		Partition:           DefaultPartition,
		ASGTagMarkers: []string{
			"aws:autoscaling:groupName",
			"elasticbeanstalk:environment-name",
		},
	}

	if v := os.Getenv("TAG_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("TAG_DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	if v := os.Getenv("TAG_ACCOUNTS"); v != "" {
		accounts := map[string]string{}
		if err := json.Unmarshal([]byte(v), &accounts); err != nil {
			return nil, fmt.Errorf("TAG_ACCOUNTS: %w", err)
		}
		for acct, env := range accounts {
			cfg.AccountEnvironments[acct] = strings.ToLower(strings.TrimSpace(env))
		}
	}
	if v := os.Getenv("TAG_ALLOWED_ROLES"); v != "" {
		cfg.AllowedRoleNames = splitCSV(v)
	}
	if v := os.Getenv("TAG_ROLE_NAME"); v != "" {
		cfg.RoleName = strings.TrimSpace(v)
	}
	if v := os.Getenv("TAG_EXTERNAL_ID"); v != "" {
		cfg.ExternalID = strings.TrimSpace(v)
	}
	if v := os.Getenv("TAG_DEFAULT_MANAGEDBY"); v != "" {
		cfg.DefaultManagedBy = strings.TrimSpace(v)
	}
	if v := os.Getenv("TAG_CONFLICT_POLICY"); v != "" {
		cfg.ConflictPolicy = ConflictPolicy(strings.ToLower(strings.TrimSpace(v)))
	}
	if v := os.Getenv("TAG_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("TAG_MAX_CONCURRENCY: %w", err)
		}
		cfg.MaxConcurrency = n
	}
	if v := os.Getenv("TAG_MAX_ATTEMPTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("TAG_MAX_ATTEMPTS: %w", err)
		}
		cfg.MaxAttempts = n
	}
	if v := os.Getenv("TAG_DEDUP_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("TAG_DEDUP_TTL: %w", err)
		}
		cfg.DedupTTL = d
	}
	if v := os.Getenv("TAG_DEDUP_MAX_ENTRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("TAG_DEDUP_MAX_ENTRIES: %w", err)
		}
		cfg.DedupMaxEntries = n
	}
	if v := os.Getenv("TAG_LOG_LEVEL"); v != "" {
		cfg.LogLevel = strings.ToLower(strings.TrimSpace(v))
	}
	if v := os.Getenv("TAG_PARTITION"); v != "" {
		cfg.Partition = strings.TrimSpace(v)
	}
	if v := os.Getenv("TAG_OWN_ACCOUNT_ID"); v != "" {
		cfg.OwnAccountID = strings.TrimSpace(v)
	}
	if v := os.Getenv("TAG_ASG_TAG_MARKERS"); v != "" {
		cfg.ASGTagMarkers = splitCSV(v)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate enforces the configuration invariants.
func (c *Config) Validate() error {
	if len(c.AccountEnvironments) == 0 {
		return errors.New("TAG_ACCOUNTS must map at least one account ID to an environment")
	}
	for acct, env := range c.AccountEnvironments {
		if len(acct) != 12 || !isDigits(acct) {
			return fmt.Errorf("account %q: account IDs must be 12 digits", acct)
		}
		if !ValidEnvironments[env] {
			return fmt.Errorf("account %s: environment %q must be one of dev, qa, prod", acct, env)
		}
	}
	switch c.ConflictPolicy {
	case ConflictPreserve, ConflictOverwrite:
	default:
		return fmt.Errorf("conflict policy %q must be preserve or overwrite", c.ConflictPolicy)
	}
	if c.MaxConcurrency < 1 {
		return errors.New("max concurrency must be at least 1")
	}
	if c.MaxAttempts < 1 {
		return errors.New("max attempts must be at least 1")
	}
	if c.DedupTTL <= 0 {
		return errors.New("dedupe TTL must be positive")
	}
	if c.Partition == "" {
		return errors.New("partition must not be empty")
	}
	if !c.RoleAllowed(c.RoleName) {
		return fmt.Errorf("role %q is not in the allowlist (TAG_ALLOWED_ROLES)", c.RoleName)
	}
	if c.OwnAccountID != "" && (len(c.OwnAccountID) != 12 || !isDigits(c.OwnAccountID)) {
		return fmt.Errorf("TAG_OWN_ACCOUNT_ID %q: account IDs must be 12 digits", c.OwnAccountID)
	}
	return nil
}

// RoleAllowed reports whether a cross-account role name is allowlisted.
func (c *Config) RoleAllowed(name string) bool {
	for _, r := range c.AllowedRoleNames {
		if r == name {
			return true
		}
	}
	return false
}

// EnvironmentFor returns the enforced environment for an account.
func (c *Config) EnvironmentFor(account string) (string, bool) {
	env, ok := c.AccountEnvironments[account]
	return env, ok && env != ""
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

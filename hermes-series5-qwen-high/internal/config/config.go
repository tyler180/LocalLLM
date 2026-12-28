// Package config loads and validates the tag-compliance pipeline
// configuration: account-to-environment mappings, the cross-account role
// allowlist, required tags, dry-run mode and concurrency limits.
//
// Configuration is supplied as JSON via the TAG_COMPLIANCE_CONFIG
// environment variable (rendered by Terraform) so the same binary works
// in every environment without rebuilds.
package config

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Default values applied when the corresponding JSON fields are absent.
const (
	DefaultManagedBy    = "tag-compliance-pipeline"
	DefaultConcurrency  = 5
	MaxConcurrency      = 50
	MinConcurrency      = 1
	DefaultRequiredTags = "managedby,createdby"
)

var (
	accountIDRe = regexp.MustCompile(`^\d{12}$`)
	roleARNRe   = regexp.MustCompile(`^arn:aws[\w-]*:iam::(\d{12}):role/[\w+=,.@/-]+$`)
	envNameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

// Config is the validated pipeline configuration.
type Config struct {
	// PipelineAccount is the account running the Lambda. Requests for
	// this account use the Lambda's own credentials; every other account
	// must appear in CrossAccountRoles.
	PipelineAccount string `json:"pipeline_account,omitempty"`

	// DryRun defaults to true: the pipeline plans and logs tagging
	// actions but never calls tagging APIs until explicitly disabled.
	DryRun *bool `json:"dry_run,omitempty"`

	// DefaultManagedBy is the value applied to the "managedby" tag when a
	// resource lacks it.
	DefaultManagedBy string `json:"default_managedby,omitempty"`

	// RequiredTags are the tag keys every resource must carry. The
	// pipeline enforces their presence (adding them when missing) and
	// reports conflicts when they exist with a different value.
	RequiredTags []string `json:"required_tags,omitempty"`

	// Environments maps environment name (dev/qa/prod/...) to the list of
	// AWS account IDs belonging to it. Every account that can emit events
	// must appear in exactly one environment.
	Environments map[string][]string `json:"environments"`

	// CrossAccountRoles is the allowlist of cross-account roles, keyed by
	// target account ID, valued by role ARN. The pipeline refuses to
	// assume any role not present here, even if IAM would allow it.
	CrossAccountRoles map[string]string `json:"cross_account_roles,omitempty"`

	// Concurrency bounds the number of messages processed in parallel
	// within one Lambda invocation (default 5).
	Concurrency int `json:"concurrency,omitempty"`
}

// Load parses and validates configuration JSON. An empty or nil input
// yields a minimal valid default configuration (dry-run on, no accounts).
func Load(raw []byte) (*Config, error) {
	cfg := &Config{}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.DryRun == nil {
		dry := true
		c.DryRun = &dry
	}
	if c.DefaultManagedBy == "" {
		c.DefaultManagedBy = DefaultManagedBy
	}
	if c.Concurrency == 0 {
		c.Concurrency = DefaultConcurrency
	}
	if len(c.RequiredTags) == 0 {
		c.RequiredTags = strings.Split(DefaultRequiredTags, ",")
	}
}

// Validate enforces the invariants the pipeline relies on.
func (c *Config) Validate() error {
	if c.PipelineAccount != "" && !accountIDRe.MatchString(c.PipelineAccount) {
		return fmt.Errorf("pipeline_account %q is not a 12-digit account ID", c.PipelineAccount)
	}
	if len(c.Environments) == 0 {
		return fmt.Errorf("environments mapping is empty")
	}
	seen := map[string]string{} // account -> environment
	for env, accounts := range c.Environments {
		if !envNameRe.MatchString(env) {
			return fmt.Errorf("invalid environment name %q", env)
		}
		if len(accounts) == 0 {
			return fmt.Errorf("environment %q has no accounts", env)
		}
		for _, acct := range accounts {
			if !accountIDRe.MatchString(acct) {
				return fmt.Errorf("environment %q contains invalid account ID %q", env, acct)
			}
			if prev, ok := seen[acct]; ok {
				return fmt.Errorf("account %s mapped to both %q and %q", acct, prev, env)
			}
			seen[acct] = env
		}
	}
	for acct, arn := range c.CrossAccountRoles {
		if !accountIDRe.MatchString(acct) {
			return fmt.Errorf("cross_account_roles key %q is not a 12-digit account ID", acct)
		}
		m := roleARNRe.FindStringSubmatch(arn)
		if m == nil {
			return fmt.Errorf("cross-account role for %s is not a valid IAM role ARN: %q", acct, arn)
		}
		// The role must live in the account whose resources it tags; a
		// role ARN pointing elsewhere would be an exfiltration vector.
		if m[1] != acct {
			return fmt.Errorf("cross-account role for account %s belongs to account %s: %q", acct, m[1], arn)
		}
		if _, ok := seen[acct]; !ok {
			return fmt.Errorf("cross-account role configured for unmapped account %s", acct)
		}
	}
	if c.Concurrency < MinConcurrency || c.Concurrency > MaxConcurrency {
		return fmt.Errorf("concurrency %d out of range [%d,%d]", c.Concurrency, MinConcurrency, MaxConcurrency)
	}
	for _, k := range c.RequiredTags {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("required tag keys must be non-empty")
		}
	}
	return nil
}

// EnvironmentFor returns the environment an account belongs to.
func (c *Config) EnvironmentFor(account string) (string, bool) {
	for env, accounts := range c.Environments {
		for _, a := range accounts {
			if a == account {
				return env, true
			}
		}
	}
	return "", false
}

// RoleARNFor returns the allowlisted cross-account role ARN for an
// account, if any. This is the code-level allowlist check performed
// before any sts:AssumeRole call.
func (c *Config) RoleARNFor(account string) (string, bool) {
	arn, ok := c.CrossAccountRoles[account]
	return arn, ok
}

// IsDryRun reports whether the pipeline is in dry-run mode (the default).
func (c *Config) IsDryRun() bool { return c.DryRun == nil || *c.DryRun }

// HasRequiredTag reports whether key is one of the required tag keys.
func (c *Config) HasRequiredTag(key string) bool {
	for _, k := range c.RequiredTags {
		if k == key {
			return true
		}
	}
	return false
}

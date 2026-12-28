// Package config loads pipeline configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config is the immutable runtime configuration of the tagger Lambda.
type Config struct {
	// LambdaAccountID is the account hosting the pipeline Lambda.
	LambdaAccountID string
	// DefaultEnvironment is applied when no account mapping matches.
	DefaultEnvironment string
	// AccountEnvironments maps AWS account IDs to environments (dev, qa, prod).
	AccountEnvironments map[string]string
	// CrossAccountRoles lists role ARNs (in member accounts) that the Lambda
	// may assume to tag resources. Only exact matches are authorized.
	CrossAccountRoles map[string]string // roleArn -> accountID
	// ManagedByValue is the value written to the managedby tag.
	ManagedByValue string
	// DryRun is true by default; false only when DRY_RUN is explicitly "false".
	DryRun bool
	// MaxConcurrency bounds parallel tagging within a batch (default 5).
	MaxConcurrency int
	// MaxAttempts bounds retries for throttling/transient errors.
	MaxAttempts int
	// RequiredTags are the tag keys the pipeline must guarantee.
	RequiredTags []string
}

// Load reads configuration from the process environment.
func Load() (*Config, error) {
	c := &Config{
		LambdaAccountID:     os.Getenv("LAMBDA_ACCOUNT_ID"),
		DefaultEnvironment:  strings.ToLower(os.Getenv("DEFAULT_ENVIRONMENT")),
		AccountEnvironments: map[string]string{},
		CrossAccountRoles:   map[string]string{},
		ManagedByValue:      os.Getenv("MANAGEDBY_VALUE"),
		DryRun:              true,
		MaxConcurrency:      5,
		MaxAttempts:         5,
		RequiredTags:        []string{"managedby", "createdby"},
	}
	if c.ManagedByValue == "" {
		c.ManagedByValue = "tag-compliance-pipeline"
	}

	for _, pair := range strings.Split(os.Getenv("ACCOUNT_ENVIRONMENTS"), ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("ACCOUNT_ENVIRONMENTS entry %q must be accountId=environment", pair)
		}
		c.AccountEnvironments[kv[0]] = strings.ToLower(strings.TrimSpace(kv[1]))
	}

	for _, pair := range strings.Split(os.Getenv("CROSS_ACCOUNT_ROLES"), ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		// format: roleArn:accountId — split on the LAST colon since ARNs contain colons.
		idx := strings.LastIndex(pair, ":")
		if idx <= 0 || !strings.Contains(pair[:idx], ":role/") {
			return nil, fmt.Errorf("CROSS_ACCOUNT_ROLES entry %q must be roleArn:accountId", pair)
		}
		c.CrossAccountRoles[pair[:idx]] = pair[idx+1:]
	}

	if v := os.Getenv("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("DRY_RUN: %w", err)
		}
		c.DryRun = b
	}
	if v := os.Getenv("MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("MAX_CONCURRENCY: invalid %q", v)
		}
		c.MaxConcurrency = n
	}
	if v := os.Getenv("MAX_ATTEMPTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("MAX_ATTEMPTS: invalid %q", v)
		}
		c.MaxAttempts = n
	}
	if v := os.Getenv("REQUIRED_TAGS"); v != "" {
		parts := strings.Split(v, ",")
		tags := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				tags = append(tags, strings.ToLower(p))
			}
		}
		if len(tags) > 0 {
			c.RequiredTags = tags
		}
	}
	if c.DefaultEnvironment == "" {
		return nil, fmt.Errorf("DEFAULT_ENVIRONMENT is required")
	}
	if c.LambdaAccountID == "" {
		return nil, fmt.Errorf("LAMBDA_ACCOUNT_ID is required")
	}
	return c, nil
}

// RoleForAccount returns the allowlisted cross-account role ARN for account,
// if one is configured. Only exact account matches authorize assumption.
func (c *Config) RoleForAccount(account string) (string, bool) {
	for arn, acct := range c.CrossAccountRoles {
		if acct == account {
			return arn, true
		}
	}
	return "", false
}

// EnvironmentFor resolves the environment for an account from the configured
// dev/qa/prod account mappings, falling back to DefaultEnvironment.
func (c *Config) EnvironmentFor(account string) string {
	if env, ok := c.AccountEnvironments[account]; ok {
		return env
	}
	return c.DefaultEnvironment
}

// Package config loads pipeline configuration from environment variables.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// MaxConcurrencyCap is the hard ceiling for in-batch worker concurrency.
const MaxConcurrencyCap = 5

// RoleConfig describes the allowlisted cross-account role for one member account.
type RoleConfig struct {
	RoleName   string `json:"role_name"`
	ExternalID string `json:"external_id,omitempty"`
}

// Config is the fully resolved pipeline configuration.
type Config struct {
	// DryRun defaults to true: planned tag writes are logged, never executed.
	DryRun bool
	// MaxConcurrency is clamped to MaxConcurrencyCap (5).
	MaxConcurrency int
	// AccountEnv maps source AWS account IDs to the environment tag value.
	AccountEnv map[string]string
	// Roles is the cross-account role allowlist, keyed by account ID.
	Roles map[string]RoleConfig
	// RequiredTags lists tag keys every resource must carry.
	RequiredTags []string
	// ManagedByValue is the value applied to the managedby tag when missing.
	ManagedByValue string
	// RetryAttempts is the in-function retry budget for throttling errors.
	RetryAttempts int
}

// Load reads configuration from the environment.
//
//	TAGPIPE_DRY_RUN             (default "true")
//	TAGPIPE_MAX_CONCURRENCY     (default 5, hard cap 5)
//	TAGPIPE_ACCOUNT_ENV          JSON map accountID -> environment
//	TAGPIPE_ROLE_ALLOWLIST       JSON map accountID -> {role_name, external_id?}
//	TAGPIPE_REQUIRED_TAGS        comma separated (default "managedby,createdby")
//	TAGPIPE_MANAGEDBY            default managedby value (default "tag-compliance")
//	TAGPIPE_RETRY_ATTEMPTS       (default 3)
//	TAGPIPE_LOG_LEVEL            debug|info|warn|error
func Load() (Config, error) {
	c := Config{
		DryRun:         true,
		MaxConcurrency: MaxConcurrencyCap,
		AccountEnv:     map[string]string{},
		Roles:          map[string]RoleConfig{},
		RequiredTags:   []string{"managedby", "createdby"},
		ManagedByValue: "tag-compliance",
		RetryAttempts:  3,
	}

	if v := os.Getenv("TAGPIPE_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("TAGPIPE_DRY_RUN: %w", err)
		}
		c.DryRun = b
	}
	if v := os.Getenv("TAGPIPE_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return c, fmt.Errorf("TAGPIPE_MAX_CONCURRENCY: %w", err)
		}
		if n > MaxConcurrencyCap {
			n = MaxConcurrencyCap
		}
		if n < 1 {
			n = 1
		}
		c.MaxConcurrency = n
	}
	if v := os.Getenv("TAGPIPE_ACCOUNT_ENV"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.AccountEnv); err != nil {
			return c, fmt.Errorf("TAGPIPE_ACCOUNT_ENV: %w", err)
		}
	}
	if v := os.Getenv("TAGPIPE_ROLE_ALLOWLIST"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.Roles); err != nil {
			return c, fmt.Errorf("TAGPIPE_ROLE_ALLOWLIST: %w", err)
		}
	}
	if v := os.Getenv("TAGPIPE_REQUIRED_TAGS"); v != "" {
		c.RequiredTags = nil
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				c.RequiredTags = append(c.RequiredTags, t)
			}
		}
	}
	if v := os.Getenv("TAGPIPE_MANAGEDBY"); v != "" {
		c.ManagedByValue = v
	}
	if v := os.Getenv("TAGPIPE_RETRY_ATTEMPTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return c, fmt.Errorf("TAGPIPE_RETRY_ATTEMPTS: invalid %q", v)
		}
		c.RetryAttempts = n
	}

	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// Validate enforces invariants: required tag keys must include managedby and
// createdby, and at least one account->environment mapping must exist.
func (c Config) Validate() error {
	has := func(key string) bool {
		for _, t := range c.RequiredTags {
			if t == key {
				return true
			}
		}
		return false
	}
	if !has("managedby") {
		return errors.New("required tags must include managedby")
	}
	if !has("createdby") {
		return errors.New("required tags must include createdby")
	}
	if len(c.AccountEnv) == 0 {
		return errors.New("at least one account->environment mapping is required")
	}
	for acct, role := range c.Roles {
		if role.RoleName == "" {
			return fmt.Errorf("role allowlist entry %q has empty role_name", acct)
		}
	}
	if c.MaxConcurrency > MaxConcurrencyCap {
		return fmt.Errorf("max concurrency %d exceeds cap %d", c.MaxConcurrency, MaxConcurrencyCap)
	}
	return nil
}

// Environment returns the enforced environment tag value for an account.
func (c Config) Environment(account string) (string, bool) {
	v, ok := c.AccountEnv[account]
	return v, ok
}

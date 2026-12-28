// Package config loads pipeline configuration from environment variables.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// AllowedEnvironments lists the environments an account may be mapped to.
var AllowedEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Config is the resolved runtime configuration of the tag compliance pipeline.
type Config struct {
	// DryRun defaults to true. When true the pipeline logs planned tag
	// changes but never calls any tagging API.
	DryRun bool
	// AccountEnv maps AWS account IDs to their enforced environment
	// (dev, qa or prod).
	AccountEnv map[string]string
	// ManagedBy is the default value for the required "managedby" tag.
	ManagedBy string
	// MemberRoles maps AWS account IDs to the cross-account IAM role ARN
	// used to tag resources in that account. Only accounts listed here are
	// reachable; everything else is skipped (allowlist enforcement).
	MemberRoles map[string]string
	// HubAccountID is the account the pipeline itself runs in. Resources in
	// this account are tagged with the Lambda execution role directly
	// instead of assuming a member role.
	HubAccountID string
	// MaxConcurrency bounds the number of messages processed in parallel.
	MaxConcurrency int
	// DedupTTL is how long a processed CloudTrail event ID is remembered.
	DedupTTL time.Duration
	// MaxRetries is the number of in-function retries for transient AWS
	// errors (throttling etc.) before the message is failed back to SQS.
	MaxRetries int
	// RetryBaseBackoff is the base delay for exponential backoff.
	RetryBaseBackoff time.Duration
}

// Load reads configuration from the process environment.
func Load() (*Config, error) { return LoadFromEnv(os.Getenv) }

// LoadFromEnv resolves configuration using the provided environment reader.
// It is the test seam for Load.
func LoadFromEnv(get func(string) string) (*Config, error) {
	cfg := &Config{
		DryRun:           true,
		AccountEnv:       map[string]string{},
		ManagedBy:        "platform-team",
		MemberRoles:      map[string]string{},
		HubAccountID:     strings.TrimSpace(get("TAG_HUB_ACCOUNT_ID")),
		MaxConcurrency:   5,
		DedupTTL:         10 * time.Minute,
		MaxRetries:       3,
		RetryBaseBackoff: 250 * time.Millisecond,
	}

	if v := strings.TrimSpace(get("TAG_DRY_RUN")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("TAG_DRY_RUN must be a boolean: %w", err)
		}
		cfg.DryRun = b
	}

	if v := strings.TrimSpace(get("TAG_ACCOUNT_ENV_MAP")); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.AccountEnv); err != nil {
			return nil, fmt.Errorf("TAG_ACCOUNT_ENV_MAP must be a JSON object of account to environment: %w", err)
		}
	}
	for acct, env := range cfg.AccountEnv {
		if !AllowedEnvironments[env] {
			return nil, fmt.Errorf("account %s maps to invalid environment %q (allowed: dev, qa, prod)", acct, env)
		}
	}

	if v := strings.TrimSpace(get("TAG_MEMBER_ROLES")); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.MemberRoles); err != nil {
			return nil, fmt.Errorf("TAG_MEMBER_ROLES must be a JSON object of account to role ARN: %w", err)
		}
	}

	if v := strings.TrimSpace(get("TAG_MANAGEDBY_VALUE")); v != "" {
		cfg.ManagedBy = v
	}
	if cfg.ManagedBy == "" {
		return nil, fmt.Errorf("TAG_MANAGEDBY_VALUE must not be empty (managedby is a required tag)")
	}

	if v := strings.TrimSpace(get("TAG_MAX_CONCURRENCY")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return nil, fmt.Errorf("TAG_MAX_CONCURRENCY must be an integer between 1 and 100: %w", err)
		}
		cfg.MaxConcurrency = n
	}
	if v := strings.TrimSpace(get("TAG_DEDUP_TTL_SECONDS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("TAG_DEDUP_TTL_SECONDS must be a positive integer: %w", err)
		}
		cfg.DedupTTL = time.Duration(n) * time.Second
	}
	if v := strings.TrimSpace(get("TAG_MAX_RETRIES")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 10 {
			return nil, fmt.Errorf("TAG_MAX_RETRIES must be an integer between 0 and 10: %w", err)
		}
		cfg.MaxRetries = n
	}
	if v := strings.TrimSpace(get("TAG_RETRY_BASE_BACKOFF_MS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("TAG_RETRY_BASE_BACKOFF_MS must be a positive integer: %w", err)
		}
		cfg.RetryBaseBackoff = time.Duration(n) * time.Millisecond
	}

	return cfg, nil
}

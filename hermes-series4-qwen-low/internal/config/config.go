// Package config loads pipeline configuration from environment variables so
// the same Lambda artifact can be deployed to many accounts/environments.
package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// MaxAllowedConcurrency is the hard ceiling for in-batch worker concurrency.
// The EventBridge-to-SQS design plus SQS visibility timeouts make unbounded
// fan-out unsafe; five workers is the documented operational limit.
const MaxAllowedConcurrency = 5

// ValidEnvironments is the closed set of environment values an account may
// map to. Anything else is a configuration error.
var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Config is the resolved pipeline configuration.
type Config struct {
	// DryRun logs intended tag mutations without calling EC2/RDS tag APIs.
	// Defaults to true: a misconfigured pipeline must never silently retag
	// production resources.
	DryRun bool

	// AccountEnvMap maps source AWS account IDs to their enforced
	// environment tag value (dev/qa/prod).
	AccountEnvMap map[string]string

	// AllowedRoleArns is the cross-account role allowlist. Only roles whose
	// ARN matches one of these entries (wildcards supported per ARN segment)
	// may be assumed in member accounts.
	AllowedRoleArns []string

	// RequiredTags lists tag keys every created resource must carry.
	RequiredTags []string

	// ManagedByValue is the default value applied to the managedby tag when
	// the resource does not already carry one and the pipeline is allowed to
	// write tags.
	ManagedByValue string

	// MaxConcurrency is the number of in-batch workers (capped at
	// MaxAllowedConcurrency).
	MaxConcurrency int

	// MaxRetries is the number of retries for throttling errors on tag API
	// calls before the message is reported as a batch item failure.
	MaxRetries int

	// RetryBaseDelay is the base backoff delay for throttling retries.
	RetryBaseDelay time.Duration

	// DedupTTL is how long processed CloudTrail event IDs are remembered to
	// absorb SQS at-least-once redelivery.
	DedupTTL time.Duration

	// Sleep allows tests to skip real backoff waits.
	Sleep func(ctx context.Context, d time.Duration) error

	// LogLevel is the slog level name.
	LogLevel string
}

// Load reads configuration from the process environment.
func Load() (Config, error) { return FromEnv(os.Getenv) }

// FromEnv builds a Config using the provided getter; exported for tests.
func FromEnv(get func(string) string) (Config, error) {
	cfg := Config{
		DryRun:          true,
		AccountEnvMap:   map[string]string{},
		AllowedRoleArns: []string{},
		RequiredTags:    []string{"managedby", "createdby"},
		ManagedByValue:  "tag-compliance-pipeline",
		MaxConcurrency:  MaxAllowedConcurrency,
		MaxRetries:      3,
		RetryBaseDelay:  200 * time.Millisecond,
		DedupTTL:        10 * time.Minute,
		LogLevel:        "info",
		Sleep:           sleepContext,
	}

	if v := get("TAG_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("TAG_DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}

	if v := get("TAG_ACCOUNT_ENV_MAP"); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.AccountEnvMap); err != nil {
			return cfg, fmt.Errorf("TAG_ACCOUNT_ENV_MAP must be a JSON object: %w", err)
		}
		for acct, env := range cfg.AccountEnvMap {
			if !ValidEnvironments[env] {
				return cfg, fmt.Errorf("TAG_ACCOUNT_ENV_MAP: account %s maps to invalid environment %q (want dev/qa/prod)", acct, env)
			}
			if acct == "" {
				return cfg, errors.New("TAG_ACCOUNT_ENV_MAP: empty account ID key")
			}
		}
	}

	if v := get("TAG_ALLOWED_ROLE_ARNS"); v != "" {
		for _, arn := range strings.Split(v, ",") {
			if arn = strings.TrimSpace(arn); arn != "" {
				cfg.AllowedRoleArns = append(cfg.AllowedRoleArns, arn)
			}
		}
	}

	if v := get("TAG_REQUIRED_TAGS"); v != "" {
		cfg.RequiredTags = nil
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				cfg.RequiredTags = append(cfg.RequiredTags, t)
			}
		}
		if len(cfg.RequiredTags) == 0 {
			return cfg, errors.New("TAG_REQUIRED_TAGS: no tag keys provided")
		}
	}

	if v := get("TAG_MANAGEDBY_VALUE"); v != "" {
		cfg.ManagedByValue = v
	}

	if v := get("TAG_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("TAG_MAX_CONCURRENCY: %w", err)
		}
		if n < 1 {
			return cfg, errors.New("TAG_MAX_CONCURRENCY: must be >= 1")
		}
		cfg.MaxConcurrency = n
	}
	if cfg.MaxConcurrency > MaxAllowedConcurrency {
		cfg.MaxConcurrency = MaxAllowedConcurrency
	}

	if v := get("TAG_MAX_RETRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("TAG_MAX_RETRIES: %w", err)
		}
		cfg.MaxRetries = n
	}

	if v := get("TAG_RETRY_BASE_DELAY_MS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("TAG_RETRY_BASE_DELAY_MS: %w", err)
		}
		cfg.RetryBaseDelay = time.Duration(n) * time.Millisecond
	}

	if v := get("TAG_DEDUP_TTL_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("TAG_DEDUP_TTL_SECONDS: %w", err)
		}
		cfg.DedupTTL = time.Duration(n) * time.Second
	}

	if v := get("LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}

	return cfg, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

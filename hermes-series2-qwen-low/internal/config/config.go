// Package config loads the tag-compliance pipeline configuration from
// environment variables. Everything is configurable; nothing here contacts
// AWS.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultManagedBy is applied when MANAGED_BY is not set.
	DefaultManagedBy = "tag-compliance-pipeline"
	// DefaultMaxConcurrency is the default number of messages processed
	// concurrently inside a single SQS batch.
	DefaultMaxConcurrency = 5
	// MaxAllowedConcurrency is a hard cap. The benchmark requires bounding
	// concurrency to five; values above this are clamped down.
	MaxAllowedConcurrency = 5
	// DefaultDedupeTTL bounds how long a processed event id is remembered.
	DefaultDedupeTTL = 10 * time.Minute
	// DefaultDedupeMaxEntries bounds the in-memory dedupe cache size.
	DefaultDedupeMaxEntries = 10000
)

// Config is the resolved pipeline configuration.
type Config struct {
	// AccountEnvMap maps AWS account IDs to environments (dev/qa/prod or any
	// other configured value). It is required and must be non-empty.
	AccountEnvMap map[string]string
	// ManagedBy is the value used for the required "managedby" tag.
	ManagedBy string
	// RoleAllowlist maps target account IDs to the IAM role ARN that may be
	// assumed to operate in that account. Accounts absent from this map
	// cannot be operated on cross-account.
	RoleAllowlist map[string]string
	// DryRun enables analyze-only mode. It defaults to true.
	DryRun bool
	// MaxConcurrency bounds in-batch message concurrency (capped at
	// MaxAllowedConcurrency).
	MaxConcurrency int
	// LogLevel is the slog level name (debug, info, warn, error).
	LogLevel string
	// DedupeTTL is how long duplicate event ids are suppressed.
	DedupeTTL time.Duration
	// HomeAccount, when set, avoids an STS GetCallerIdentity call at cold
	// start. When empty it is resolved lazily on first cross-account use.
	HomeAccount string
}

// Load reads configuration from the process environment.
func Load() (*Config, error) {
	cfg := &Config{
		ManagedBy:   getEnv("MANAGED_BY", DefaultManagedBy),
		LogLevel:    strings.ToLower(getEnv("LOG_LEVEL", "info")),
		HomeAccount: strings.TrimSpace(os.Getenv("HOME_ACCOUNT")),
	}

	if raw := os.Getenv("ACCOUNT_ENV_MAP"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.AccountEnvMap); err != nil {
			return nil, fmt.Errorf("ACCOUNT_ENV_MAP is not valid JSON: %w", err)
		}
	}
	if err := validateAccountEnvMap(cfg.AccountEnvMap); err != nil {
		return nil, err
	}

	if raw := os.Getenv("ROLE_ALLOWLIST"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.RoleAllowlist); err != nil {
			return nil, fmt.Errorf("ROLE_ALLOWLIST is not valid JSON: %w", err)
		}
		for account, arn := range cfg.RoleAllowlist {
			if !strings.HasPrefix(arn, "arn:aws:iam::") || !strings.Contains(arn, ":role/") {
				return nil, fmt.Errorf("ROLE_ALLOWLIST entry for %s is not an IAM role ARN: %q", account, arn)
			}
		}
	}

	cfg.DryRun = parseBool(getEnv("DRY_RUN", "true"), true)

	maxConcurrency := DefaultMaxConcurrency
	if raw := os.Getenv("MAX_CONCURRENCY"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return nil, fmt.Errorf("MAX_CONCURRENCY is not an integer: %w", err)
		}
		maxConcurrency = n
	}
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	if maxConcurrency > MaxAllowedConcurrency {
		maxConcurrency = MaxAllowedConcurrency
	}
	cfg.MaxConcurrency = maxConcurrency

	cfg.DedupeTTL = DefaultDedupeTTL
	if raw := os.Getenv("DEDUPE_TTL_SECONDS"); raw != "" {
		secs, err := strconv.Atoi(raw)
		if err != nil || secs <= 0 {
			return nil, fmt.Errorf("DEDUPE_TTL_SECONDS must be a positive integer: %q", raw)
		}
		cfg.DedupeTTL = time.Duration(secs) * time.Second
	}

	return cfg, nil
}

func validateAccountEnvMap(m map[string]string) error {
	if len(m) == 0 {
		return fmt.Errorf("ACCOUNT_ENV_MAP must be set to a non-empty JSON object mapping account IDs to environments")
	}
	for account, env := range m {
		if account == "" || strings.TrimSpace(account) == "" {
			return fmt.Errorf("ACCOUNT_ENV_MAP contains an empty account ID")
		}
		if strings.TrimSpace(env) == "" {
			return fmt.Errorf("ACCOUNT_ENV_MAP entry for %s has an empty environment", account)
		}
	}
	return nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func parseBool(raw string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return fallback
	}
}

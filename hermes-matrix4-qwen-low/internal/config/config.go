// Package config loads the runtime configuration for the tag compliance
// pipeline from environment variables (Lambda configuration).
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Defaults applied when the corresponding environment variable is unset.
const (
	defaultDryRun              = true
	defaultMaxConcurrency      = 5
	defaultRequiredTags        = "managedby,createdby"
	defaultAssumeRoleName      = "TagEnforcementRole"
	defaultBatchSize           = 10
	defaultMaxRetries          = 4
	defaultBaseBackoffMS       = 200
	defaultMaxConcurrencyBound = 5
)

// Config is the fully-resolved pipeline configuration.
type Config struct {
	// DryRun causes evaluation and logging without calling tagging APIs.
	// Defaults to true: the pipeline is audit-only until explicitly enforced.
	DryRun bool
	// MaxConcurrency bounds parallel resource tagging inside one SQS batch.
	// Always capped at MaxConcurrencyBound (5).
	MaxConcurrency int
	// MaxConcurrencyBound is the hard ceiling for parallelism (5).
	MaxConcurrencyBound int
	// AccountEnv maps AWS account IDs to enforced environment values,
	// e.g. {"111122223333":"dev","222233334444":"prod"}.
	AccountEnv map[string]string
	// AllowedRoleARNs lists the cross-account roles the pipeline may assume
	// to tag resources in foreign accounts. Any other assumed role in an
	// event is rejected.
	AllowedRoleARNs []string
	// AssumeRoleName is the role name assumed inside target accounts when
	// the event's account differs from this pipeline's account.
	AssumeRoleName string
	// RequiredTags lists tags every resource must carry.
	RequiredTags []string
	// ManagedByDefault is applied to resources missing the managedby tag.
	// When empty, a missing managedby is reported as a violation.
	ManagedByDefault string
	// AWSAccountID is this pipeline's own account. Events from other
	// accounts trigger cross-account role assumption.
	AWSAccountID string
	// BatchSize is advisory (mirrors the Lambda event source mapping).
	BatchSize int
	// MaxRetries for retryable (throttling) tag API errors.
	MaxRetries int
	// BaseBackoff is the base delay for exponential backoff between retries.
	BaseBackoffMS int
}

// Load reads configuration from the environment. It never contacts AWS.
func Load() (Config, error) {
	cfg := Config{
		DryRun:              boolEnv("TAG_DRY_RUN", defaultDryRun),
		MaxConcurrency:      intEnv("TAG_MAX_CONCURRENCY", defaultMaxConcurrency),
		MaxConcurrencyBound: defaultMaxConcurrencyBound,
		AssumeRoleName:      stringEnv("TAG_ASSUME_ROLE_NAME", defaultAssumeRoleName),
		ManagedByDefault:    stringEnv("TAG_MANAGED_BY_DEFAULT", ""),
		AWSAccountID:        stringEnv("TAG_AWS_ACCOUNT_ID", ""),
		BatchSize:           intEnv("TAG_BATCH_SIZE", defaultBatchSize),
		MaxRetries:          intEnv("TAG_MAX_RETRIES", defaultMaxRetries),
		BaseBackoffMS:       intEnv("TAG_BASE_BACKOFF_MS", defaultBaseBackoffMS),
	}

	if cfg.MaxConcurrency <= 0 || cfg.MaxConcurrency > cfg.MaxConcurrencyBound {
		cfg.MaxConcurrency = cfg.MaxConcurrencyBound
	}

	if raw := strings.TrimSpace(os.Getenv("TAG_ACCOUNT_ENV_MAP")); raw != "" {
		cfg.AccountEnv = map[string]string{}
		if err := json.Unmarshal([]byte(raw), &cfg.AccountEnv); err != nil {
			return Config{}, fmt.Errorf("TAG_ACCOUNT_ENV_MAP: %w", err)
		}
	}
	if cfg.AccountEnv == nil {
		cfg.AccountEnv = map[string]string{}
	}

	cfg.AllowedRoleARNs = csvEnv("TAG_ALLOWED_ROLE_ARNS")

	req := csvEnv("TAG_REQUIRED_TAGS")
	if len(req) == 0 {
		req = strings.Split(defaultRequiredTags, ",")
	}
	cfg.RequiredTags = req

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks the configuration is coherent.
func (c Config) Validate() error {
	if c.MaxConcurrency <= 0 || c.MaxConcurrency > c.MaxConcurrencyBound {
		return fmt.Errorf("max concurrency must be between 1 and %d", c.MaxConcurrencyBound)
	}
	for _, t := range c.RequiredTags {
		if strings.TrimSpace(t) == "" {
			return fmt.Errorf("required tag names must not be empty")
		}
	}
	for _, k := range []string{"managedby", "createdby"} {
		if !c.hasRequired(k) {
			return fmt.Errorf("required tags must include %q", k)
		}
	}
	return nil
}

func (c Config) hasRequired(tag string) bool {
	for _, t := range c.RequiredTags {
		if strings.EqualFold(t, tag) {
			return true
		}
	}
	return false
}

func boolEnv(key string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return def
		}
		return b
	}
	return def
}

func intEnv(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return def
		}
		return n
	}
	return def
}

func stringEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func csvEnv(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

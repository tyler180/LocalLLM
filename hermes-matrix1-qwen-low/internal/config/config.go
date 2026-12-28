// Package config loads and validates the pipeline configuration. It is
// fully driven by a getter function (usually os.Getenv) so tests can run
// offline with synthetic environments.
package config

import (
	"fmt"
	"strconv"
	"strings"
)

// Config is the validated pipeline configuration.
type Config struct {
	// RequiredTags are tag keys every managed resource must carry.
	RequiredTags []string
	// AccountToEnvironment maps AWS account ids to logical environments.
	AccountToEnvironment map[string]string
	// AllowedRoles maps account id -> role ARNs that may be assumed to
	// apply tags in that account (cross-account allowlist).
	AllowedRoles map[string][]string
	// RoleName is the IAM role name assumed in target accounts.
	RoleName string
	// ExternalID pins sts:ExternalId when assuming roles (optional).
	ExternalID string
	// DryRun defaults to true: decisions are logged, no tagging calls.
	DryRun bool
	// MaxConcurrency bounds in-flight tagging work (max 5).
	MaxConcurrency int
	// DLQName is the dead-letter queue for poisoned messages.
	DLQName string
	// MaxReceiveCount after which a message is considered poisoned.
	MaxReceiveCount int
	// LogLevel: debug|info|warn|error.
	LogLevel string
	// ValidEnvironments restricts environment tag values.
	ValidEnvironments []string
	// SkipASGManaged skips instances carrying autoscaling tags.
	SkipASGManaged bool
}

// Load reads configuration via getenv and validates it.
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		RequiredTags:         []string{"managedby", "createdby"},
		AccountToEnvironment: map[string]string{},
		AllowedRoles:         map[string][]string{},
		RoleName:             "aws-tag-compliance-role",
		DryRun:               true,
		MaxConcurrency:       5,
		MaxReceiveCount:      5,
		LogLevel:             "info",
		ValidEnvironments:    []string{"dev", "qa", "prod"},
		SkipASGManaged:       true,
	}

	if v := getenv("TAG_REQUIRED_TAGS"); v != "" {
		c.RequiredTags = splitCSV(v)
	}
	// TAG_ACCOUNT_ENV: "111111111111=dev,222222222222=prod"
	for _, pair := range strings.Split(getenv("TAG_ACCOUNT_ENV"), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && k != "" {
			c.AccountToEnvironment[k] = strings.TrimSpace(v)
		}
	}
	// TAG_ALLOWED_ROLES: "111111111111=arn:aws:iam::111111111111:role/tagger,arn:aws:iam::111111111111:role/tagger2;222222222222=arn:aws:iam::222222222222:role/tagger"
	// Account pairs are separated by ';'; multiple role ARNs for one account
	// are separated by ','.
	for _, pair := range strings.Split(getenv("TAG_ALLOWED_ROLES"), ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" {
			continue
		}
		for _, r := range strings.Split(v, ",") {
			if r = strings.TrimSpace(r); r != "" {
				c.AllowedRoles[k] = append(c.AllowedRoles[k], r)
			}
		}
	}
	if v := getenv("TAG_ROLE_NAME"); v != "" {
		c.RoleName = v
	}
	if v := getenv("TAG_EXTERNAL_ID"); v != "" {
		c.ExternalID = v
	}
	if v := getenv("TAG_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("TAG_DRY_RUN must be a boolean: %w", err)
		}
		c.DryRun = b
	}
	if v := getenv("TAG_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return c, fmt.Errorf("TAG_MAX_CONCURRENCY must be a positive integer: %w", err)
		}
		c.MaxConcurrency = n
	}
	if v := getenv("TAG_DLQ_NAME"); v != "" {
		c.DLQName = v
	}
	if v := getenv("TAG_MAX_RECEIVE_COUNT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return c, fmt.Errorf("TAG_MAX_RECEIVE_COUNT must be a positive integer: %w", err)
		}
		c.MaxReceiveCount = n
	}
	if v := getenv("TAG_LOG_LEVEL"); v != "" {
		c.LogLevel = v
	}
	if v := getenv("TAG_VALID_ENVIRONMENTS"); v != "" {
		c.ValidEnvironments = splitCSV(v)
	}
	if v := getenv("TAG_SKIP_ASG_MANAGED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("TAG_SKIP_ASG_MANAGED must be a boolean: %w", err)
		}
		c.SkipASGManaged = b
	}

	if c.MaxConcurrency > 5 {
		return c, fmt.Errorf("TAG_MAX_CONCURRENCY must be between 1 and 5 (architecture bound), got %d", c.MaxConcurrency)
	}
	if len(c.RequiredTags) == 0 {
		return c, fmt.Errorf("at least one required tag must be configured")
	}
	if len(c.AccountToEnvironment) == 0 {
		return c, fmt.Errorf("TAG_ACCOUNT_ENV must map at least one account to an environment")
	}
	for acct, env := range c.AccountToEnvironment {
		if !contains(c.ValidEnvironments, env) {
			return c, fmt.Errorf("account %s maps to unknown environment %q", acct, env)
		}
	}
	return c, nil
}

// EnvironmentFor returns the configured environment for an account.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.AccountToEnvironment[accountID]
	return env, ok
}

// AllowedRoleFor returns the allowlisted role ARNs for an account.
func (c Config) AllowedRoleFor(accountID string) []string {
	return c.AllowedRoles[accountID]
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

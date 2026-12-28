// Package config loads pipeline configuration from environment variables.
//
// Every knob is injected through the environment so the same binary runs in
// Lambda (environment block), local tests, and future runtimes.
package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// MaxAllowedConcurrency is the hard ceiling for parallel resource processing
// inside a single Lambda invocation. The task contract requires bounding
// concurrency to five; values above the ceiling are clamped.
const MaxAllowedConcurrency = 5

// Config is the resolved pipeline configuration.
type Config struct {
	// DryRun plans tag changes and logs them without calling any mutating
	// AWS API. Defaults to true: the pipeline is safe to deploy before the
	// account mappings and role allowlist are fully wired.
	DryRun bool

	// MaxConcurrency is the number of resources processed in parallel.
	MaxConcurrency int

	// ManagedByDefault is the value applied to the "managedby" tag when the
	// resource does not already carry one and no better source exists.
	ManagedByDefault string

	// EnvironmentByAccount maps AWS account IDs to enforced environments
	// (dev/qa/prod). The environment tag is derived from this mapping, never
	// from caller-supplied tags.
	EnvironmentByAccount map[string]string

	// AllowedRoleNames is the allowlist of cross-account role names the
	// pipeline may assume to tag resources in member accounts.
	AllowedRoleNames []string

	// AssumeRoleName is the role name assumed in target accounts.
	AssumeRoleName string

	// SessionName is the STS session name used when assuming roles.
	SessionName string

	// OwnAccount is the account the pipeline itself runs in. Resources in
	// this account are tagged with the base credentials; everything else
	// goes through an assumed role. Empty means "single account mode".
	OwnAccount string

	// DedupeTTLSeconds is how long a processed message key is remembered to
	// suppress duplicate deliveries.
	DedupeTTLSeconds int
}

// EnvironmentFor returns the enforced environment for an account, if mapped.
func (c *Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.EnvironmentByAccount[accountID]
	return env, ok
}

// RoleAllowed reports whether a role name is on the assume-role allowlist.
func (c *Config) RoleAllowed(roleName string) bool {
	for _, n := range c.AllowedRoleNames {
		if strings.EqualFold(n, roleName) {
			return true
		}
	}
	return false
}

// LoadFromEnv builds a Config using the provided environment accessor.
// getenv is injected so tests can supply fixtures without touching os.Environ.
func LoadFromEnv(getenv func(string) string) (*Config, error) {
	cfg := &Config{
		DryRun:               true,
		MaxConcurrency:       MaxAllowedConcurrency,
		ManagedByDefault:     "platform-tagging",
		AssumeRoleName:       "TagEnforcerRole",
		SessionName:          "tag-enforcer",
		AllowedRoleNames:     []string{"TagEnforcerRole"},
		DedupeTTLSeconds:     900,
		EnvironmentByAccount: map[string]string{},
	}

	if v := getenv("TAGPIPE_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("TAGPIPE_DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}

	if v := getenv("TAGPIPE_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("TAGPIPE_MAX_CONCURRENCY: %w", err)
		}
		if n < 1 {
			n = 1
		}
		if n > MaxAllowedConcurrency {
			n = MaxAllowedConcurrency
		}
		cfg.MaxConcurrency = n
	}

	if v := getenv("TAGPIPE_MANAGED_BY_DEFAULT"); v != "" {
		cfg.ManagedByDefault = v
	}

	if v := getenv("TAGPIPE_ACCOUNT_ENV_JSON"); v != "" {
		m := map[string]string{}
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return nil, fmt.Errorf("TAGPIPE_ACCOUNT_ENV_JSON: %w", err)
		}
		for acct, env := range m {
			switch env {
			case "dev", "qa", "prod":
				m[acct] = env
			default:
				return nil, fmt.Errorf("TAGPIPE_ACCOUNT_ENV_JSON: account %s has invalid environment %q", acct, env)
			}
		}
		cfg.EnvironmentByAccount = m
	}

	if v := getenv("TAGPIPE_ALLOWED_ROLES"); v != "" {
		var roles []string
		for _, r := range strings.Split(v, ",") {
			if r = strings.TrimSpace(r); r != "" {
				roles = append(roles, r)
			}
		}
		if len(roles) == 0 {
			return nil, fmt.Errorf("TAGPIPE_ALLOWED_ROLES: empty allowlist")
		}
		cfg.AllowedRoleNames = roles
	}

	if v := getenv("TAGPIPE_ASSUME_ROLE_NAME"); v != "" {
		cfg.AssumeRoleName = v
	}
	if v := getenv("TAGPIPE_SESSION_NAME"); v != "" {
		cfg.SessionName = v
	}
	if v := getenv("TAGPIPE_OWN_ACCOUNT"); v != "" {
		cfg.OwnAccount = v
	}
	if v := getenv("TAGPIPE_DEDUPE_TTL_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("TAGPIPE_DEDUPE_TTL_SECONDS: %w", err)
		}
		cfg.DedupeTTLSeconds = n
	}

	return cfg, nil
}

// Package config holds runtime configuration for the tag compliance pipeline,
// loaded from environment variables so the same binary works locally and in Lambda.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config is the fully resolved pipeline configuration.
type Config struct {
	// RequiredTags lists tag keys every compliant resource must carry.
	// Defaults to ["managedby", "createdby"] when unset.
	RequiredTags []string

	// AccountEnvironments maps AWS account IDs to their enforced
	// environment value (dev/qa/prod). Example:
	// TAG_ACCOUNT_ENVIRONMENTS="111111111111=dev,222222222222=prod"
	AccountEnvironments map[string]string

	// AllowedRoles maps account IDs to a comma-separated list of role
	// names that may be assumed in that account for tagging operations.
	// Example: TAG_ALLOWED_ROLES="111111111111=tag-pipeline-role,222222222222=tag-pipeline-role"
	AllowedRoles map[string][]string

	// DefaultRoleName is assumed when an account is not present in
	// AllowedRoles. Empty means "never assume cross-account roles".
	DefaultRoleName string

	// DryRun when true logs intended tag operations without calling AWS.
	// Defaults to true (fail-safe).
	DryRun bool

	// MaxConcurrency bounds in-flight tagging work. Capped at 5 by the
	// pipeline regardless of what is configured here.
	MaxConcurrency int

	// Environment value applied when an account is not mapped. If empty,
	// unmapped accounts cause the resource to be reported non-compliant
	// rather than guessed.
	UnmappedAccountBehavior string // "skip" or "flag"
}

const maxAllowedConcurrency = 5

// Load reads configuration from environment variables.
func Load() (Config, error) {
	cfg := Config{
		RequiredTags:            []string{"managedby", "createdby"},
		AccountEnvironments:     map[string]string{},
		AllowedRoles:            map[string][]string{},
		DryRun:                  true,
		MaxConcurrency:          maxAllowedConcurrency,
		UnmappedAccountBehavior: "flag",
	}

	if v := os.Getenv("TAG_REQUIRED_TAGS"); v != "" {
		cfg.RequiredTags = splitCSV(v)
	}

	if v := os.Getenv("TAG_ACCOUNT_ENVIRONMENTS"); v != "" {
		m, err := parseKVMap(v)
		if err != nil {
			return cfg, fmt.Errorf("TAG_ACCOUNT_ENVIRONMENTS: %w", err)
		}
		cfg.AccountEnvironments = m
	}

	if v := os.Getenv("TAG_ALLOWED_ROLES"); v != "" {
		m, err := parseKVListMap(v)
		if err != nil {
			return cfg, fmt.Errorf("TAG_ALLOWED_ROLES: %w", err)
		}
		cfg.AllowedRoles = m
	}

	cfg.DefaultRoleName = os.Getenv("TAG_DEFAULT_ROLE_NAME")

	if v := os.Getenv("TAG_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("TAG_DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}

	if v := os.Getenv("TAG_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("TAG_MAX_CONCURRENCY: must be a positive integer, got %q", v)
		}
		if n > maxAllowedConcurrency {
			n = maxAllowedConcurrency
		}
		cfg.MaxConcurrency = n
	}

	if v := os.Getenv("TAG_UNMAPPED_ACCOUNT_BEHAVIOR"); v != "" {
		if v != "skip" && v != "flag" {
			return cfg, fmt.Errorf("TAG_UNMAPPED_ACCOUNT_BEHAVIOR: must be 'skip' or 'flag', got %q", v)
		}
		cfg.UnmappedAccountBehavior = v
	}

	return cfg, nil
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseKVMap(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid pair %q (expected key=value)", pair)
		}
		out[k] = v
	}
	return out, nil
}

func parseKVListMap(s string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid pair %q (expected key=v1|v2 or key=value)", pair)
		}
		// Values are pipe-separated to avoid clashing with the CSV pair separator.
		vals := strings.Split(v, "|")
		list := make([]string, 0, len(vals))
		for _, val := range vals {
			val = strings.TrimSpace(val)
			if val != "" {
				list = append(list, val)
			}
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("pair %q has no role names", pair)
		}
		out[k] = list
	}
	return out, nil
}

// EnvironmentFor returns the enforced environment value for an account.
func (c Config) EnvironmentFor(accountID string) (string, bool) {
	env, ok := c.AccountEnvironments[accountID]
	return env, ok
}

// RoleAllowed reports whether roleName may be assumed in accountID.
func (c Config) RoleAllowed(accountID, roleName string) bool {
	roles, ok := c.AllowedRoles[accountID]
	if ok {
		for _, r := range roles {
			if r == roleName {
				return true
			}
		}
		return false
	}
	if c.DefaultRoleName == "" {
		return false
	}
	return roleName == c.DefaultRoleName
}

// Package config loads and validates the tag compliance pipeline configuration.
//
// All settings are supplied via environment variables so the same code runs in
// AWS Lambda (variables set by Terraform) and in local tooling (tagaudit).
// Nothing here reads AWS credentials or contacts AWS.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ValidEnvironments is the closed set of environment values the pipeline enforces.
var ValidEnvironments = []string{"dev", "qa", "prod"}

// Config is the resolved, validated pipeline configuration.
type Config struct {
	// AccountEnvironments maps AWS account IDs to the environment they belong to.
	// The "environment" tag is enforced from this mapping.
	AccountEnvironments map[string]string

	// AccountRoles maps AWS account IDs to the IAM role ARN the pipeline assumes
	// to tag resources in that account (cross-account scenario). Accounts that
	// are absent from this map are tagged with the pipeline's own credentials.
	AccountRoles map[string]string

	// AllowedRolePatterns is a glob allowlist (with "*" wildcards). Every role
	// ARN in AccountRoles must match at least one pattern before it is assumed.
	AllowedRolePatterns []string

	// ManagedBy is the value enforced for the "managedby" tag. Required.
	ManagedBy string

	// DryRun plans tag changes and logs them without calling any tag API.
	// Defaults to true: the pipeline never mutates resources unless explicitly
	// switched to enforcement mode.
	DryRun bool

	// MaxConcurrency caps the number of events processed in parallel inside a
	// single Lambda invocation. Defaults to 5.
	MaxConcurrency int

	// DedupTTL is how long an event ID is remembered for duplicate suppression.
	DedupTTL time.Duration

	// DedupMaxEntries caps the in-memory dedup cache size (oldest entries evicted).
	DedupMaxEntries int

	// AssumeRoleSession is the RoleSessionName used when assuming cross-account roles.
	AssumeRoleSession string

	// AssumeRoleExternalID is an optional external id passed to sts:AssumeRole.
	AssumeRoleExternalID string
}

// Environment variable names understood by the pipeline.
const (
	EnvAccountEnvironments  = "TAG_ACCOUNT_ENVIRONMENTS"
	EnvAccountRoles         = "TAG_ACCOUNT_ROLES"
	EnvAllowedRolePatterns  = "TAG_ALLOWED_ROLE_PATTERNS"
	EnvManagedBy            = "TAG_MANAGEDBY"
	EnvDryRun               = "TAG_DRY_RUN"
	EnvMaxConcurrency       = "TAG_MAX_CONCURRENCY"
	EnvDedupTTLSeconds      = "TAG_DEDUP_TTL_SECONDS"
	EnvDedupMaxEntries      = "TAG_DEDUP_MAX_ENTRIES"
	EnvAssumeRoleSession    = "TAG_ASSUME_ROLE_SESSION"
	EnvAssumeRoleExternalID = "TAG_ASSUME_ROLE_EXTERNAL_ID"
)

// Defaults applied when the corresponding environment variable is unset.
const (
	DefaultMaxConcurrency    = 5
	DefaultDedupTTL          = 15 * time.Minute
	DefaultDedupMaxEntries   = 10000
	DefaultAssumeRoleSession = "tag-compliance-pipeline"
)

var allEnvNames = []string{
	EnvAccountEnvironments,
	EnvAccountRoles,
	EnvAllowedRolePatterns,
	EnvManagedBy,
	EnvDryRun,
	EnvMaxConcurrency,
	EnvDedupTTLSeconds,
	EnvDedupMaxEntries,
	EnvAssumeRoleSession,
	EnvAssumeRoleExternalID,
}

// LoadFromEnv builds a Config from the process environment.
func LoadFromEnv() (Config, error) {
	return LoadFromMap(envMap(os.Getenv))
}

func envMap(get func(string) string) map[string]string {
	m := make(map[string]string, len(allEnvNames))
	for _, name := range allEnvNames {
		if v := get(name); v != "" {
			m[name] = v
		}
	}
	return m
}

// LoadFromMap builds a Config from an explicit environment map (used by tests
// and the local tagaudit tool). Missing values fall back to defaults.
func LoadFromMap(env map[string]string) (Config, error) {
	c := Config{
		DryRun:              true,
		MaxConcurrency:      DefaultMaxConcurrency,
		DedupTTL:            DefaultDedupTTL,
		DedupMaxEntries:     DefaultDedupMaxEntries,
		AssumeRoleSession:   DefaultAssumeRoleSession,
		AccountEnvironments: map[string]string{},
		AccountRoles:        map[string]string{},
	}

	var err error
	if c.AccountEnvironments, err = jsonStringMap(env[EnvAccountEnvironments]); err != nil {
		return c, fmt.Errorf("%s: %w", EnvAccountEnvironments, err)
	}
	if c.AccountRoles, err = jsonStringMap(env[EnvAccountRoles]); err != nil {
		return c, fmt.Errorf("%s: %w", EnvAccountRoles, err)
	}
	if c.AllowedRolePatterns, err = jsonList(env[EnvAllowedRolePatterns]); err != nil {
		return c, fmt.Errorf("%s: %w", EnvAllowedRolePatterns, err)
	}

	c.ManagedBy = strings.TrimSpace(env[EnvManagedBy])

	if s := env[EnvDryRun]; s != "" {
		if c.DryRun, err = strconv.ParseBool(s); err != nil {
			return c, fmt.Errorf("%s: %w", EnvDryRun, err)
		}
	}
	if s := env[EnvMaxConcurrency]; s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return c, fmt.Errorf("%s: %w", EnvMaxConcurrency, err)
		}
		c.MaxConcurrency = n
	}
	if s := env[EnvDedupTTLSeconds]; s != "" {
		secs, err := strconv.Atoi(s)
		if err != nil {
			return c, fmt.Errorf("%s: %w", EnvDedupTTLSeconds, err)
		}
		c.DedupTTL = time.Duration(secs) * time.Second
	}
	if s := env[EnvDedupMaxEntries]; s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return c, fmt.Errorf("%s: %w", EnvDedupMaxEntries, err)
		}
		c.DedupMaxEntries = n
	}
	if s := env[EnvAssumeRoleSession]; s != "" {
		c.AssumeRoleSession = s
	}
	c.AssumeRoleExternalID = env[EnvAssumeRoleExternalID]

	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

func jsonStringMap(s string) (map[string]string, error) {
	if strings.TrimSpace(s) == "" {
		return map[string]string{}, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func jsonList(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var l []string
	if err := json.Unmarshal([]byte(s), &l); err != nil {
		return nil, err
	}
	return l, nil
}

// Validate rejects inconsistent or unsafe configuration.
func (c Config) Validate() error {
	var errs []error

	if len(c.AccountEnvironments) == 0 {
		errs = append(errs, errors.New("at least one account environment mapping is required ("+EnvAccountEnvironments+")"))
	}
	for acct, envName := range c.AccountEnvironments {
		if !validEnvironment(envName) {
			errs = append(errs, fmt.Errorf("account %s: environment %q is not one of %v", acct, envName, ValidEnvironments))
		}
	}

	if c.ManagedBy == "" {
		errs = append(errs, errors.New(EnvManagedBy+" is required (value enforced for the managedby tag)"))
	}

	for acct, role := range c.AccountRoles {
		if !strings.HasPrefix(role, "arn:") {
			errs = append(errs, fmt.Errorf("account %s: role %q is not an ARN", acct, role))
			continue
		}
		if _, ok := c.AccountEnvironments[acct]; !ok {
			errs = append(errs, fmt.Errorf("account %s: a role is configured but the account has no environment mapping", acct))
		}
		if len(c.AllowedRolePatterns) == 0 {
			errs = append(errs, fmt.Errorf("account %s: cross-account roles are configured but no allowed role patterns are set (%s)", acct, EnvAllowedRolePatterns))
		} else if !c.RoleAllowed(role) {
			errs = append(errs, fmt.Errorf("account %s: role %q does not match any allowed role pattern", acct, role))
		}
	}

	if c.MaxConcurrency < 1 || c.MaxConcurrency > 1000 {
		errs = append(errs, fmt.Errorf("%s must be between 1 and 1000", EnvMaxConcurrency))
	}
	if c.DedupTTL <= 0 {
		errs = append(errs, errors.New(EnvDedupTTLSeconds+" must be positive"))
	}
	if c.DedupMaxEntries < 1 {
		errs = append(errs, errors.New(EnvDedupMaxEntries+" must be positive"))
	}
	if c.AssumeRoleSession == "" {
		errs = append(errs, errors.New(EnvAssumeRoleSession+" must not be empty"))
	}

	return errors.Join(errs...)
}

func validEnvironment(e string) bool {
	for _, v := range ValidEnvironments {
		if v == e {
			return true
		}
	}
	return false
}

// EnvironmentFor returns the enforced environment for an account.
func (c Config) EnvironmentFor(account string) (string, bool) {
	e, ok := c.AccountEnvironments[account]
	return e, ok
}

// RoleFor returns the cross-account role configured for an account, if any.
func (c Config) RoleFor(account string) (string, bool) {
	r, ok := c.AccountRoles[account]
	return r, ok
}

// RoleAllowed reports whether a role ARN matches the allowlist.
func (c Config) RoleAllowed(arn string) bool {
	for _, pattern := range c.AllowedRolePatterns {
		if globMatch(pattern, arn) {
			return true
		}
	}
	return false
}

// globMatch implements "*" wildcard matching where "*" also spans "/".
func globMatch(pattern, s string) bool {
	var b strings.Builder
	b.WriteString("^")
	for _, part := range strings.Split(pattern, "*") {
		b.WriteString(regexp.QuoteMeta(part))
		b.WriteString(".*")
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}
	return re.MatchString(s)
}

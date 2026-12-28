package pipeline

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultDedupTTL is how long a successfully processed SQS message id is
	// remembered so redeliveries are suppressed.
	DefaultDedupTTL = 10 * time.Minute
	// DefaultMaxRetries is the number of in-invocation retries for throttled
	// AWS API calls (attempts = MaxRetries + 1).
	DefaultMaxRetries = 3
	// DefaultMaxInFlight bounds how many resources are processed concurrently
	// within one Lambda invocation.
	DefaultMaxInFlight = 5
	// DefaultRoleArnTemplate is the cross-account role ARN template. It must
	// contain the {account} and {role} placeholders.
	DefaultRoleArnTemplate = "arn:aws:iam::{account}:role/{role}"
)

// AllowedEnvironments is the set of environment values that may appear in the
// account-to-environment mapping.
var AllowedEnvironments = map[string]bool{
	"dev":  true,
	"qa":   true,
	"prod": true,
}

// Config is the resolved pipeline configuration.
type Config struct {
	// EnvAccountMap maps AWS account IDs to the environment (dev/qa/prod)
	// that the pipeline enforces on resources created in that account.
	EnvAccountMap map[string]string
	// RequiredTags lists the tag keys enforced on every created resource.
	RequiredTags []string
	// ManagedByDefault is the value applied to the managedby tag when the
	// resource does not already carry one. Empty means: report a compliance
	// violation instead of inventing a value.
	ManagedByDefault string
	// DryRun logs the tagging plan without calling any write API. Defaults
	// to true; set DRY_RUN=false to apply.
	DryRun bool
	// AllowedRoleNames is the allowlist of cross-account role names the
	// pipeline may assume to tag resources in foreign accounts.
	AllowedRoleNames []string
	// RoleArnTemplate renders role ARNs from an account ID and role name.
	RoleArnTemplate string
	// SelfAccountID is the account the Lambda runs in. Empty means it is
	// resolved at runtime via STS GetCallerIdentity.
	SelfAccountID string
	// MaxInFlight bounds per-invocation concurrency.
	MaxInFlight int
	// DedupTTL bounds duplicate-suppression memory.
	DedupTTL time.Duration
	// MaxRetries is the retry budget for throttled API calls.
	MaxRetries int
}

// ConfigFromEnv builds a Config from an environment lookup function (os.Getenv
// in production, a stub in tests). Dry-run defaults to true: the pipeline only
// writes tags when DRY_RUN is explicitly false.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		DryRun:          true,
		RoleArnTemplate: DefaultRoleArnTemplate,
		MaxInFlight:     DefaultMaxInFlight,
		DedupTTL:        DefaultDedupTTL,
		MaxRetries:      DefaultMaxRetries,
		RequiredTags:    []string{"managedby", "createdby"},
	}

	if v := strings.TrimSpace(getenv("ENV_ACCOUNT_MAP")); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.EnvAccountMap); err != nil {
			return cfg, fmt.Errorf("ENV_ACCOUNT_MAP must be a JSON object mapping account IDs to environments: %w", err)
		}
	}
	for acct, env := range cfg.EnvAccountMap {
		if !AllowedEnvironments[env] {
			return cfg, fmt.Errorf("ENV_ACCOUNT_MAP: environment %q for account %s is not one of dev/qa/prod", env, acct)
		}
	}

	if v := strings.TrimSpace(getenv("REQUIRED_TAGS")); v != "" {
		cfg.RequiredTags = splitCSV(v)
	}
	cfg.ManagedByDefault = strings.TrimSpace(getenv("MANAGEDBY_DEFAULT"))

	if v := strings.TrimSpace(getenv("DRY_RUN")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("DRY_RUN must be a boolean: %w", err)
		}
		cfg.DryRun = b
	}

	cfg.AllowedRoleNames = splitCSV(getenv("ALLOWED_ROLE_NAMES"))
	if v := strings.TrimSpace(getenv("ROLE_ARN_TEMPLATE")); v != "" {
		cfg.RoleArnTemplate = v
	}
	if !strings.Contains(cfg.RoleArnTemplate, "{account}") || !strings.Contains(cfg.RoleArnTemplate, "{role}") {
		return cfg, fmt.Errorf("ROLE_ARN_TEMPLATE must contain {account} and {role} placeholders")
	}

	cfg.SelfAccountID = strings.TrimSpace(getenv("SELF_ACCOUNT_ID"))

	if v := strings.TrimSpace(getenv("MAX_INFLIGHT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("MAX_INFLIGHT must be a positive integer")
		}
		cfg.MaxInFlight = n
	}
	if v := strings.TrimSpace(getenv("MAX_RETRIES")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("MAX_RETRIES must be zero or greater")
		}
		cfg.MaxRetries = n
	}

	return cfg, nil
}

func splitCSV(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

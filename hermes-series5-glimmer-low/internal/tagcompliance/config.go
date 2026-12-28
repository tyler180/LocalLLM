package tagcompliance

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config controls enforcement. DryRun defaults to true: set DRY_RUN=false
// explicitly to write tags. AccountEnvironments maps source account ID to
// the required environment value. Roles maps source account ID to the only
// cross-account role ARN this pipeline may assume.
type Config struct {
	AccountEnvironments map[string]string `json:"account_environments"`
	Roles               map[string]string `json:"roles"`
	ManagedBy           string            `json:"managed_by"`
	DryRun              bool              `json:"dry_run"`
	MaxAttempts         int               `json:"max_attempts"`
}

// LoadConfig reads configuration from environment. TAG_CONFIG_JSON may
// contain the full JSON form; otherwise ACCOUNT_ENVIRONMENTS_JSON and
// ROLES_JSON (JSON objects) plus MANAGED_BY / DRY_RUN are used.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{AccountEnvironments: map[string]string{}, Roles: map[string]string{}, ManagedBy: "tag-compliance", DryRun: true, MaxAttempts: 4}
	if raw := getenv("TAG_CONFIG_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return cfg, fmt.Errorf("parse TAG_CONFIG_JSON: %w", err)
		}
		return cfg.normalize()
	}
	if raw := getenv("ACCOUNT_ENVIRONMENTS_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.AccountEnvironments); err != nil {
			return cfg, fmt.Errorf("parse ACCOUNT_ENVIRONMENTS_JSON: %w", err)
		}
	}
	if raw := getenv("ROLES_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.Roles); err != nil {
			return cfg, fmt.Errorf("parse ROLES_JSON: %w", err)
		}
	}
	if v := getenv("MANAGED_BY"); v != "" {
		cfg.ManagedBy = v
	}
	if v := getenv("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return cfg, fmt.Errorf("parse DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}
	if v := getenv("MAX_ATTEMPTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("invalid MAX_ATTEMPTS %q", v)
		}
		cfg.MaxAttempts = n
	}
	return cfg.normalize()
}

func (c Config) normalize() (Config, error) {
	if c.AccountEnvironments == nil {
		c.AccountEnvironments = map[string]string{}
	}
	if c.Roles == nil {
		c.Roles = map[string]string{}
	}
	if c.ManagedBy == "" {
		c.ManagedBy = "tag-compliance"
	}
	if c.MaxAttempts < 1 {
		c.MaxAttempts = 4
	}
	for acct, env := range c.AccountEnvironments {
		if len(acct) != 12 || env == "" {
			return c, fmt.Errorf("invalid account/environment mapping %q=%q", acct, env)
		}
	}
	for acct, role := range c.Roles {
		if !strings.HasPrefix(role, "arn:aws:iam::"+acct+":role/") {
			return c, fmt.Errorf("role for account %s must be in that account: %q", acct, role)
		}
	}
	return c, nil
}

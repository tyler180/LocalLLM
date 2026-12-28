package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	DryRun           bool
	ManagedBy        string
	AccountEnv       map[string]string // source account ID -> environment
	AllowlistedRoles []string          // role ARNs allowed for cross-account assume
	RoleARNs         map[string]string // source account ID -> role ARN to assume
	OwnAccountID     string
	MaxConcurrency   int
	MaxRetries       int
	RetryBaseDelayMS int
}

func Load() (*Config, error) {
	c := &Config{
		DryRun: true, ManagedBy: "tag-compliance", MaxConcurrency: 5, MaxRetries: 3, RetryBaseDelayMS: 100,
		AccountEnv: map[string]string{},
	}
	if v := os.Getenv("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("DRY_RUN: %w", err)
		}
		c.DryRun = b
	}
	if v := os.Getenv("MANAGED_BY"); v != "" {
		c.ManagedBy = v
	}
	if v := os.Getenv("ACCOUNT_ENV_MAP"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.AccountEnv); err != nil {
			return nil, fmt.Errorf("ACCOUNT_ENV_MAP: %w", err)
		}
	}
	if v := os.Getenv("ALLOWLISTED_ROLE_ARNS"); v != "" {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.AllowlistedRoles = append(c.AllowlistedRoles, p)
			}
		}
	}
	if v := os.Getenv("ROLE_ARNS"); v != "" {
		c.RoleARNs = map[string]string{}
		if err := json.Unmarshal([]byte(v), &c.RoleARNs); err != nil {
			return nil, fmt.Errorf("ROLE_ARNS: %w", err)
		}
	}
	c.OwnAccountID = os.Getenv("AWS_ACCOUNT_ID")
	if v := os.Getenv("MAX_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.MaxConcurrency = n
		}
	}
	return c, nil
}

func (c *Config) EnvFor(account string) (string, bool) {
	if c == nil || account == "" {
		return "", false
	}
	v, ok := c.AccountEnv[account]
	if !ok || (v != "dev" && v != "qa" && v != "prod") {
		return "", false
	}
	return v, true
}

func (c *Config) RoleAllowed(arn string) bool {
	if len(c.AllowlistedRoles) == 0 {
		return false
	}
	for _, a := range c.AllowlistedRoles {
		if a == arn {
			return true
		}
	}
	return false
}

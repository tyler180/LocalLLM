package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Config is parsed from environment variables for the Lambda.
type Config struct {
	DryRun              bool
	ManagedBy           string
	AccountEnvironments map[string]string // accountID -> dev|qa|prod
	AllowedRoles        map[string]bool   // role ARNs allowed to assume
	// RoleARNByAccount maps source account to the role to assume in that account.
	RoleARNByAccount map[string]string
	// AssumedRoleSessionName is used when assuming a role.
	AssumedRoleSessionName string
}

func validEnv(e string) bool { return e == "dev" || e == "qa" || e == "prod" }

// Load reads env vars. DRY_RUN defaults to true (dry-run by default).
func Load() (*Config, error) {
	c := &Config{
		DryRun:                 true,
		ManagedBy:              "tag-pipeline",
		AccountEnvironments:    map[string]string{},
		AllowedRoles:           map[string]bool{},
		RoleARNByAccount:       map[string]string{},
		AssumedRoleSessionName: "tag-compliance",
	}
	if v, ok := os.LookupEnv("DRY_RUN"); ok {
		switch strings.ToLower(v) {
		case "true", "1":
			c.DryRun = true
		case "false", "0":
			c.DryRun = false
		default:
			return nil, fmt.Errorf("DRY_RUN: invalid value %q", v)
		}
	}
	if v := os.Getenv("MANAGED_BY"); v != "" {
		c.ManagedBy = v
	}
	if raw := os.Getenv("ACCOUNT_ENVIRONMENTS_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.AccountEnvironments); err != nil {
			return nil, fmt.Errorf("ACCOUNT_ENVIRONMENTS_JSON: %w", err)
		}
	}
	for k, v := range c.AccountEnvironments {
		if !validEnv(v) {
			return nil, fmt.Errorf("account %s: invalid environment %q", k, v)
		}
	}
	if raw := os.Getenv("ALLOWED_ROLE_ARNS"); raw != "" {
		for _, a := range strings.Split(raw, ",") {
			a = strings.TrimSpace(a)
			if a != "" {
				c.AllowedRoles[a] = true
			}
		}
	}
	if raw := os.Getenv("ROLE_ARN_BY_ACCOUNT_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.RoleARNByAccount); err != nil {
			return nil, fmt.Errorf("ROLE_ARN_BY_ACCOUNT_JSON: %w", err)
		}
	}
	// Every mapped role must be allowlisted.
	for acct, arn := range c.RoleARNByAccount {
		if _, ok := c.AllowedRoles[arn]; !ok {
			return nil, fmt.Errorf("role %s for account %s is not allowlisted", arn, acct)
		}
	}
	return c, nil
}

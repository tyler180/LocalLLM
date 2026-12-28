package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type Config struct {
	DryRun           bool
	ManagedBy        string
	AccountEnv       map[string]string // account ID -> dev|qa|prod
	CrossAccountRole map[string]string // account ID -> role ARN allowlisted
	MaxAttempts      int
	InitialBackoffMs int
}

func Default() Config {
	return Config{
		DryRun:           true,
		ManagedBy:        "tag-compliance",
		AccountEnv:       map[string]string{},
		CrossAccountRole: map[string]string{},
		MaxAttempts:      3,
		InitialBackoffMs: 100,
	}
}

func LoadFromEnv() (Config, error) {
	c := Default()
	if v, ok := os.LookupEnv("DRY_RUN"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes":
			c.DryRun = true
		case "false", "0", "no":
			c.DryRun = false
		default:
			return c, fmt.Errorf("invalid DRY_RUN %q", v)
		}
	}
	if v := os.Getenv("MANAGED_BY"); v != "" {
		c.ManagedBy = v
	}
	if v := os.Getenv("ACCOUNT_ENVIRONMENTS_JSON"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.AccountEnv); err != nil {
			return c, fmt.Errorf("ACCOUNT_ENVIRONMENTS_JSON: %w", err)
		}
	}
	if v := os.Getenv("CROSS_ACCOUNT_ROLES_JSON"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.CrossAccountRole); err != nil {
			return c, fmt.Errorf("CROSS_ACCOUNT_ROLES_JSON: %w", err)
		}
	}
	for acct, env := range c.AccountEnv {
		switch env {
		case "dev", "qa", "prod":
		default:
			return c, fmt.Errorf("account %s: invalid environment %q", acct, env)
		}
		if !isAccountID(acct) {
			return c, fmt.Errorf("invalid account id %q", acct)
		}
	}
	for acct, role := range c.CrossAccountRole {
		if !isAccountID(acct) {
			return c, fmt.Errorf("invalid cross-account role account %q", acct)
		}
		if !strings.HasPrefix(role, "arn:aws:iam::"+acct+":role/") {
			return c, fmt.Errorf("cross-account role %q does not belong to account %s", role, acct)
		}
	}
	return c, nil
}

func isAccountID(s string) bool {
	if len(s) != 12 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

package config

import (
	"encoding/json"
	"fmt"
	"strings"
)

type Config struct {
	DryRun         bool              `json:"dryRun"`
	ManagedBy      string            `json:"managedBy"`
	AccountEnv     map[string]string `json:"accountEnv"`
	AllowedRoles   map[string]string `json:"allowedRoles"` // accountID -> role name/ARN suffix
	MaxConcurrency int               `json:"maxConcurrency"`
	MaxRetries     int               `json:"maxRetries"`
}

func Default() Config {
	return Config{DryRun: true, ManagedBy: "tag-pipeline", MaxConcurrency: 5, MaxRetries: 3, AccountEnv: map[string]string{}, AllowedRoles: map[string]string{}}
}

func Parse(raw string) (Config, error) {
	c := Default()
	if strings.TrimSpace(raw) == "" {
		return c, nil
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return c, fmt.Errorf("parse config: %w", err)
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = 5
	}
	if c.MaxRetries < 0 {
		c.MaxRetries = 3
	}
	if c.ManagedBy == "" {
		c.ManagedBy = "tag-pipeline"
	}
	if c.AccountEnv == nil {
		c.AccountEnv = map[string]string{}
	}
	if c.AllowedRoles == nil {
		c.AllowedRoles = map[string]string{}
	}
	for acct, env := range c.AccountEnv {
		switch strings.ToLower(env) {
		case "dev", "qa", "prod":
		default:
			return c, fmt.Errorf("invalid environment %q for account %s", env, acct)
		}
		c.AccountEnv[acct] = strings.ToLower(env)
	}
	return c, nil
}

func (c Config) EnvironmentFor(account string) (string, bool) {
	env, ok := c.AccountEnv[account]
	return env, ok
}

func (c Config) RoleFor(account string) (string, bool) {
	r, ok := c.AllowedRoles[account]
	return r, ok
}

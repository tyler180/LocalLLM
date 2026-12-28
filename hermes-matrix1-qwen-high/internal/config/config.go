// Package config loads pipeline configuration from environment variables.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/tags"
)

// Config is the runtime configuration for the Lambda pipeline.
type Config struct {
	// DryRun defaults to true; set TAG_DRY_RUN=false to enable writes.
	DryRun bool
	// Policy is the tag compliance policy.
	Policy tags.Policy
	// EnvironmentAccountMap maps account IDs to environments (JSON).
	EnvironmentAccountMap map[string]string
	// AllowedRoleARNs is the cross-account role allowlist.
	AllowedRoleARNs []string
	// MaxReceiveCount mirrors the queue redrive setting (informational).
	MaxReceiveCount int
	// LogLevel: debug|info|warn|error
	LogLevel string
}

// Load reads configuration from the environment with safe defaults.
// Dry-run is the default; enabling writes requires an explicit opt-in.
func Load() (Config, error) {
	cfg := Config{
		DryRun:                true, // default safe
		MaxReceiveCount:       5,
		LogLevel:              "info",
		AllowedRoleARNs:       nil,
		EnvironmentAccountMap: map[string]string{},
	}

	if v := os.Getenv("TAG_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("parsing TAG_DRY_RUN: %w", err)
		}
		cfg.DryRun = b
	}

	if v := os.Getenv("TAG_ENVIRONMENT_ACCOUNT_MAP"); v != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return cfg, fmt.Errorf("parsing TAG_ENVIRONMENT_ACCOUNT_MAP: %w", err)
		}
		cfg.EnvironmentAccountMap = m
	}

	if v := os.Getenv("TAG_ALLOWED_ROLE_ARNS"); v != "" {
		for _, s := range strings.Split(v, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				cfg.AllowedRoleARNs = append(cfg.AllowedRoleARNs, s)
			}
		}
	}

	if v := os.Getenv("TAG_MANAGED_BY_DEFAULT"); v != "" {
		cfg.Policy.ManagedByValue = v
	}
	if v := os.Getenv("TAG_DEFAULT_ENVIRONMENT"); v != "" {
		cfg.Policy.DefaultEnvironment = v
	}
	if v := os.Getenv("TAG_SKIP_ASG_MANAGED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("parsing TAG_SKIP_ASG_MANAGED: %w", err)
		}
		cfg.Policy.SkipASGManaged = b
	} else {
		cfg.Policy.SkipASGManaged = true // default on
	}
	if v := os.Getenv("TAG_MAX_RECEIVE_COUNT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("parsing TAG_MAX_RECEIVE_COUNT: %w", err)
		}
		cfg.MaxReceiveCount = n
	}
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}

	allow := map[string]bool{}
	for _, arn := range cfg.AllowedRoleARNs {
		allow[arn] = true
	}
	cfg.Policy.Environments = tags.EnvironmentMap(cfg.EnvironmentAccountMap)
	if len(allow) > 0 {
		cfg.Policy.AllowedRoleARNs = allow
	}
	return cfg, nil
}

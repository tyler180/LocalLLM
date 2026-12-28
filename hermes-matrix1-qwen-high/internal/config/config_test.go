package config

import (
	"os"
	"testing"
)

func TestLoad_DefaultsToDryRun(t *testing.T) {
	for _, k := range []string{
		"TAG_DRY_RUN", "TAG_ENVIRONMENT_ACCOUNT_MAP", "TAG_ALLOWED_ROLE_ARNS",
		"TAG_MANAGED_BY_DEFAULT", "TAG_DEFAULT_ENVIRONMENT", "TAG_SKIP_ASG_MANAGED",
		"TAG_MAX_RECEIVE_COUNT", "LOG_LEVEL",
	} {
		os.Unsetenv(k)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.DryRun {
		t.Error("dry run must default to true")
	}
	if !cfg.Policy.SkipASGManaged {
		t.Error("ASG skip must default to true")
	}
	if cfg.MaxReceiveCount != 5 {
		t.Errorf("expected maxReceiveCount 5, got %d", cfg.MaxReceiveCount)
	}
}

func TestLoad_ExplicitOverrides(t *testing.T) {
	t.Setenv("TAG_DRY_RUN", "false")
	t.Setenv("TAG_ENVIRONMENT_ACCOUNT_MAP", `{"111111111111":"dev"}`)
	t.Setenv("TAG_ALLOWED_ROLE_ARNS", "arn:aws:iam::111111111111:role/A, arn:aws:iam::222222222222:role/B")
	t.Setenv("TAG_MANAGED_BY_DEFAULT", "platform-team")
	t.Setenv("LOG_LEVEL", "debug")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DryRun {
		t.Error("TAG_DRY_RUN=false should disable dry run")
	}
	if cfg.Policy.Environments["111111111111"] != "dev" {
		t.Errorf("env map not loaded: %v", cfg.Policy.Environments)
	}
	if len(cfg.Policy.AllowedRoleARNs) != 2 || !cfg.Policy.AllowedRoleARNs["arn:aws:iam::222222222222:role/B"] {
		t.Errorf("role allowlist not parsed: %v", cfg.Policy.AllowedRoleARNs)
	}
	if cfg.Policy.ManagedByValue != "platform-team" {
		t.Errorf("managedby default not loaded: %q", cfg.Policy.ManagedByValue)
	}
}

func TestLoad_InvalidEnvMap(t *testing.T) {
	t.Setenv("TAG_ENVIRONMENT_ACCOUNT_MAP", "not json")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid JSON map")
	}
}

func TestLoad_InvalidDryRun(t *testing.T) {
	t.Setenv("TAG_DRY_RUN", "maybe")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid bool")
	}
}

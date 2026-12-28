package config

import (
	"testing"
)

func TestLoadFromEnvDefaultsDryRun(t *testing.T) {
	t.Setenv("DRY_RUN", "")
	t.Setenv("MANAGED_BY", "")
	t.Setenv("MAX_CONCURRENCY", "")
	t.Setenv("ACCOUNT_ENVIRONMENTS", "")
	t.Setenv("ROLE_BY_ACCOUNT", "")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if !cfg.DryRun {
		t.Fatal("expected DryRun default true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Fatalf("expected MaxConcurrency 5, got %d", cfg.MaxConcurrency)
	}
}

func TestValidateRejectsBadEnvironmentAndRoleAccountMismatch(t *testing.T) {
	cfg := Config{
		ManagedBy:           "platform-team",
		MaxConcurrency:      5,
		AccountEnvironments: map[string]string{"111122223333": "staging"},
		RoleByAccount:       map[string]string{"111122223333": "arn:aws:iam::444455556666:role/TagComplianceRole"},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation error for invalid environment")
	}
	cfg.AccountEnvironments["111122223333"] = "dev"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation error for role ARN account mismatch")
	}
}

func TestRoleAllowlistIsExactMatch(t *testing.T) {
	cfg := Config{RoleByAccount: map[string]string{
		"111122223333": "arn:aws:iam::111122223333:role/TagComplianceRole",
	}}
	if !cfg.IsRoleAllowed("111122223333", "arn:aws:iam::111122223333:role/TagComplianceRole") {
		t.Fatal("expected allowlisted role to pass")
	}
	if cfg.IsRoleAllowed("111122223333", "arn:aws:iam::111122223333:role/OtherRole") {
		t.Fatal("non-allowlisted role must not pass")
	}
	if cfg.IsRoleAllowed("222233334444", "arn:aws:iam::111122223333:role/TagComplianceRole") {
		t.Fatal("unknown account must not pass")
	}
}

func TestEnvironmentFor(t *testing.T) {
	cfg := Config{AccountEnvironments: map[string]string{"111122223333": "qa"}}
	if env, ok := cfg.EnvironmentFor("111122223333"); !ok || env != "qa" {
		t.Fatalf("got %q %v", env, ok)
	}
	if _, ok := cfg.EnvironmentFor("000000000000"); ok {
		t.Fatal("unknown account should not resolve")
	}
}

package config

import (
	"os"
	"testing"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"TAG_REQUIRED_TAGS", "TAG_ACCOUNT_ENVIRONMENTS", "TAG_ALLOWED_ROLES",
		"TAG_DEFAULT_ROLE_NAME", "TAG_DRY_RUN", "TAG_MAX_CONCURRENCY",
		"TAG_UNMAPPED_ACCOUNT_BEHAVIOR",
	} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Error("dry-run must default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("MaxConcurrency = %d, want 5", cfg.MaxConcurrency)
	}
	if len(cfg.RequiredTags) != 2 || cfg.RequiredTags[0] != "managedby" || cfg.RequiredTags[1] != "createdby" {
		t.Errorf("RequiredTags = %v", cfg.RequiredTags)
	}
}

func TestLoadAccountEnvironments(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_ACCOUNT_ENVIRONMENTS", "111111111111=dev,222222222222=qa,333333333333=prod")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	env, ok := cfg.EnvironmentFor("222222222222")
	if !ok || env != "qa" {
		t.Errorf("EnvironmentFor(222) = %q,%v", env, ok)
	}
	if _, ok := cfg.EnvironmentFor("999999999999"); ok {
		t.Error("unmapped account should not resolve")
	}
}

func TestLoadInvalidEnvMap(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_ACCOUNT_ENVIRONMENTS", "not-a-pair")
	if _, err := Load(); err == nil {
		t.Error("expected error for malformed TAG_ACCOUNT_ENVIRONMENTS")
	}
}

func TestLoadAllowedRoles(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_ALLOWED_ROLES", "111111111111=tag-role-a|other-role,222222222222=tag-role-b")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RoleAllowed("111111111111", "tag-role-a") {
		t.Error("tag-role-a should be allowed in 111")
	}
	if cfg.RoleAllowed("111111111111", "tag-role-b") {
		t.Error("tag-role-b must not be allowed in 111")
	}
	if cfg.RoleAllowed("999999999999", "tag-role-a") {
		t.Error("unmapped account must not allow any role without default")
	}
}

func TestDefaultRoleName(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_DEFAULT_ROLE_NAME", "tag-fallback-role")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RoleAllowed("999999999999", "tag-fallback-role") {
		t.Error("default role should be allowed for unmapped accounts")
	}
	if cfg.RoleAllowed("999999999999", "some-other-role") {
		t.Error("other roles must not be allowed")
	}
}

func TestLoadDryRunOverride(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_DRY_RUN", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DryRun {
		t.Error("TAG_DRY_RUN=false should disable dry-run")
	}
}

func TestLoadConcurrencyCap(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_MAX_CONCURRENCY", "100")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("MaxConcurrency = %d, want hard cap 5", cfg.MaxConcurrency)
	}
}

func TestLoadInvalidConcurrency(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_MAX_CONCURRENCY", "zero")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid concurrency")
	}
}

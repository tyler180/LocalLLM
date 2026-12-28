package config

import "testing"

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"TAG_DRY_RUN", "TAG_MAX_CONCURRENCY", "TAG_ACCOUNT_ENV_MAP",
		"TAG_ALLOWED_ROLE_ARNS", "TAG_REQUIRED_TAGS", "TAG_MANAGED_BY_DEFAULT",
		"TAG_ASSUME_ROLE_NAME", "TAG_AWS_ACCOUNT_ID", "TAG_BATCH_SIZE",
		"TAG_MAX_RETRIES", "TAG_BASE_BACKOFF_MS",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Error("dry run must default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("max concurrency = %d, want 5", cfg.MaxConcurrency)
	}
	if len(cfg.RequiredTags) != 2 {
		t.Errorf("required tags = %v", cfg.RequiredTags)
	}
}

func TestLoadEnvMapAndRoles(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_ACCOUNT_ENV_MAP", `{"111111111111":"dev","333333333333":"prod"}`)
	t.Setenv("TAG_ALLOWED_ROLE_ARNS", "arn:aws:iam::1:role/A, arn:aws:iam::2:role/B")
	t.Setenv("TAG_DRY_RUN", "false")
	t.Setenv("TAG_MAX_CONCURRENCY", "99") // above the bound
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DryRun {
		t.Error("dry run should be false")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("concurrency must be capped at 5, got %d", cfg.MaxConcurrency)
	}
	if cfg.AccountEnv["111111111111"] != "dev" {
		t.Errorf("env map = %v", cfg.AccountEnv)
	}
	if len(cfg.AllowedRoleARNs) != 2 {
		t.Errorf("roles = %v", cfg.AllowedRoleARNs)
	}
}

func TestLoadInvalidEnvMap(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_ACCOUNT_ENV_MAP", "not-json")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid JSON map")
	}
}

func TestLoadRequiredTagsMustIncludeManagedAndCreated(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAG_REQUIRED_TAGS", "environment,managedby")
	if _, err := Load(); err == nil {
		t.Fatal("expected error: createdby missing from required tags")
	}
}
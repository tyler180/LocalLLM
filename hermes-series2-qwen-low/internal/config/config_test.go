package config

import (
	"os"
	"strings"
	"testing"
)

func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ACCOUNT_ENV_MAP", `{"111111111111":"dev","222222222222":"prod"}`)
	t.Setenv("MANAGED_BY", "platform-team")
	t.Setenv("DRY_RUN", "true")
	t.Setenv("LOG_LEVEL", "info")
}

func TestLoadDefaults(t *testing.T) {
	baseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxConcurrency != DefaultMaxConcurrency {
		t.Errorf("MaxConcurrency = %d, want %d", cfg.MaxConcurrency, DefaultMaxConcurrency)
	}
	if !cfg.DryRun {
		t.Error("DryRun = false, want true")
	}
	if cfg.ManagedBy != "platform-team" {
		t.Errorf("ManagedBy = %q", cfg.ManagedBy)
	}
	if cfg.DedupeTTL != DefaultDedupeTTL {
		t.Errorf("DedupeTTL = %v", cfg.DedupeTTL)
	}
}

func TestLoadMissingAccountMapFails(t *testing.T) {
	t.Setenv("MANAGED_BY", "x")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ACCOUNT_ENV_MAP") {
		t.Fatalf("expected ACCOUNT_ENV_MAP error, got %v", err)
	}
}

func TestLoadInvalidJSONFails(t *testing.T) {
	t.Setenv("ACCOUNT_ENV_MAP", `{not json}`)
	t.Setenv("MANAGED_BY", "x")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestLoadEmptyEnvValueFails(t *testing.T) {
	t.Setenv("ACCOUNT_ENV_MAP", `{"111111111111":"  "}`)
	t.Setenv("MANAGED_BY", "x")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for empty environment value")
	}
}

func TestLoadConcurrencyClampedToFive(t *testing.T) {
	baseEnv(t)
	t.Setenv("MAX_CONCURRENCY", "99")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxConcurrency != MaxAllowedConcurrency {
		t.Errorf("MaxConcurrency = %d, want clamped %d", cfg.MaxConcurrency, MaxAllowedConcurrency)
	}
}

func TestLoadInvalidConcurrencyClamped(t *testing.T) {
	baseEnv(t)
	// Concurrency below 1 is clamped to 1 rather than failing: a misconfigured
	// queue consumer should still make progress, not crash-loop.
	t.Setenv("MAX_CONCURRENCY", "0")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxConcurrency != 1 {
		t.Errorf("MaxConcurrency = %d, want clamped 1", cfg.MaxConcurrency)
	}
}

func TestLoadManagedByDefault(t *testing.T) {
	// MANAGED_BY is optional; the default value is applied when unset.
	t.Setenv("ACCOUNT_ENV_MAP", `{"1":"dev"}`)
	os.Unsetenv("MANAGED_BY")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ManagedBy != DefaultManagedBy {
		t.Errorf("ManagedBy = %q, want default %q", cfg.ManagedBy, DefaultManagedBy)
	}
}

func TestLoadRoleAllowlist(t *testing.T) {
	baseEnv(t)
	t.Setenv("ROLE_ALLOWLIST", `{"333333333333":"arn:aws:iam::333333333333:role/Tagger"}`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RoleAllowlist["333333333333"] == "" {
		t.Errorf("RoleAllowlist = %v", cfg.RoleAllowlist)
	}
}

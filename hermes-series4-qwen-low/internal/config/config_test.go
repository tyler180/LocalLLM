package config

import (
	"testing"
)

func TestDefaults(t *testing.T) {
	cfg, err := FromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if !cfg.DryRun {
		t.Error("DryRun must default to true")
	}
	if cfg.MaxConcurrency != MaxAllowedConcurrency {
		t.Errorf("MaxConcurrency = %d", cfg.MaxConcurrency)
	}
	if len(cfg.RequiredTags) != 2 {
		t.Errorf("RequiredTags = %v", cfg.RequiredTags)
	}
}

func TestAccountEnvMapValidation(t *testing.T) {
	good := `{"111111111111":"dev","222222222222":"prod"}`
	cfg, err := FromEnv(func(k string) string {
		if k == "TAG_ACCOUNT_ENV_MAP" {
			return good
		}
		return ""
	})
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.AccountEnvMap["111111111111"] != "dev" || cfg.AccountEnvMap["222222222222"] != "prod" {
		t.Errorf("AccountEnvMap = %v", cfg.AccountEnvMap)
	}

	bad := `{"111111111111":"staging"}`
	_, err = FromEnv(func(k string) string {
		if k == "TAG_ACCOUNT_ENV_MAP" {
			return bad
		}
		return ""
	})
	if err == nil {
		t.Fatal("expected error for invalid environment")
	}
}

func TestConcurrencyCap(t *testing.T) {
	cfg, err := FromEnv(func(k string) string {
		if k == "TAG_MAX_CONCURRENCY" {
			return "100"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.MaxConcurrency != MaxAllowedConcurrency {
		t.Errorf("MaxConcurrency = %d, want cap %d", cfg.MaxConcurrency, MaxAllowedConcurrency)
	}
}

func TestDryRunOverride(t *testing.T) {
	cfg, err := FromEnv(func(k string) string {
		if k == "TAG_DRY_RUN" {
			return "false"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.DryRun {
		t.Error("DryRun should be false when TAG_DRY_RUN=false")
	}
}

package config_test

import (
	"testing"

	"tagcompliance/internal/config"
)

func TestFromEnvDefaultsDryRun(t *testing.T) {
	// No TAG_* env vars set in this test process: dry-run defaults on.
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if !cfg.DryRun {
		t.Error("DryRun should default to true")
	}
	if cfg.ManagedBy != "tag-compliance-pipeline" {
		t.Errorf("ManagedBy = %q", cfg.ManagedBy)
	}
}

func TestFromEnvMappingsAndValidation(t *testing.T) {
	t.Setenv("TAG_DRY_RUN", "false")
	t.Setenv("TAG_HANDLER_ACCOUNT_ID", "111111111111")
	t.Setenv("TAG_ENV_MAP", `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`)
	t.Setenv("TAG_ROLE_MAP", `{"222222222222":"arn:aws:iam::222222222222:role/TagComplianceReader","333333333333":"arn:aws:iam::333333333333:role/TagComplianceReader"}`)
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.DryRun {
		t.Error("DryRun should be false")
	}
	if env, ok := cfg.EnvironmentFor("222222222222"); !ok || env != "qa" {
		t.Errorf("EnvironmentFor(222...) = %q, %v", env, ok)
	}
	if arn, ok := cfg.RoleFor("333333333333"); !ok || arn == "" {
		t.Errorf("RoleFor(333...) = %q, %v", arn, ok)
	}
}

func TestFromEnvRejectsBadConfig(t *testing.T) {
	t.Setenv("TAG_ENV_MAP", `{"222222222222":"staging"}`)
	if _, err := config.FromEnv(); err == nil {
		t.Error("invalid environment should be rejected")
	}
	t.Setenv("TAG_ENV_MAP", `{"222222222222":"qa"}`)
	t.Setenv("TAG_ROLE_MAP", `{"222222222222":"arn:aws:iam::999999999999:role/OtherAccount"}`)
	if _, err := config.FromEnv(); err == nil {
		t.Error("role ARN in another account should be rejected")
	}
	t.Setenv("TAG_ROLE_MAP", `{"222222222222":"arn:aws:iam::222222222222:role/TagComplianceReader"}`)
	t.Setenv("TAG_DRY_RUN", "not-a-bool")
	if _, err := config.FromEnv(); err == nil {
		t.Error("invalid TAG_DRY_RUN should be rejected")
	}
}

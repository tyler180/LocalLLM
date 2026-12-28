package config

import (
	"strings"
	"testing"
)

func getenvFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func baseEnv() map[string]string {
	return map[string]string{
		"LOCAL_ACCOUNT_ID":     "111122223333",
		"ACCOUNT_ENV_MAPPINGS": `{"111122223333":"dev","444455556666":"qa","777788889999":"prod"}`,
		"ALLOWED_ACCOUNTS":     `["111122223333","444455556666","777788889999"]`,
		"MANAGED_BY":           "tag-compliance",
	}
}

func TestLoadDefaultsDryRunTrue(t *testing.T) {
	cfg, err := Load(getenvFrom(baseEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.DryRun {
		t.Fatal("dry-run must default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Fatalf("MaxConcurrency = %d, want 5", cfg.MaxConcurrency)
	}
	if env, ok := cfg.EnvironmentFor("444455556666"); !ok || env != "qa" {
		t.Fatalf("env for qa account = %q,%v", env, ok)
	}
	if !cfg.IsAllowed("777788889999") {
		t.Fatal("prod account should be allowed")
	}
	if cfg.RoleARNFor("444455556666") != "arn:aws:iam:444455556666:role/TagComplianceRole" {
		t.Fatalf("RoleARNFor = %s", cfg.RoleARNFor("444455556666"))
	}
}

func TestLoadDryRunFalseExplicit(t *testing.T) {
	m := baseEnv()
	m["DRY_RUN"] = "false"
	cfg, err := Load(getenvFrom(m))
	if err != nil || cfg.DryRun {
		t.Fatalf("dry-run false: cfg=%+v err=%v", cfg, err)
	}
}

func TestLoadRejectsBadEnvironment(t *testing.T) {
	m := baseEnv()
	m["ACCOUNT_ENV_MAPPINGS"] = `{"111122223333":"staging"}`
	if _, err := Load(getenvFrom(m)); err == nil || !strings.Contains(err.Error(), "invalid environment") {
		t.Fatalf("expected invalid environment error, got %v", err)
	}
}

func TestLoadRejectsConcurrencyAboveFive(t *testing.T) {
	m := baseEnv()
	m["MAX_CONCURRENCY"] = "6"
	if _, err := Load(getenvFrom(m)); err == nil {
		t.Fatal("expected error for MAX_CONCURRENCY=6")
	}
}

func TestLoadRequiresMappings(t *testing.T) {
	m := baseEnv()
	delete(m, "ACCOUNT_ENV_MAPPINGS")
	if _, err := Load(getenvFrom(m)); err == nil {
		t.Fatal("expected error for missing ACCOUNT_ENV_MAPPINGS")
	}
}

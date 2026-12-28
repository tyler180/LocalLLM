package config

import (
	"testing"
)

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoadDefaultsAndValidation(t *testing.T) {
	setEnv(t, map[string]string{
		"DEFAULT_ENVIRONMENT":  "dev",
		"LAMBDA_ACCOUNT_ID":    "111111111111",
		"ACCOUNT_ENVIRONMENTS": "111111111111=dev,222222222222=qa,333333333333=prod",
	})
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.DryRun {
		t.Error("DryRun must default to true")
	}
	if c.MaxConcurrency != 5 {
		t.Errorf("MaxConcurrency = %d, want 5", c.MaxConcurrency)
	}
	if c.EnvironmentFor("222222222222") != "qa" {
		t.Errorf("qa mapping wrong")
	}
	if c.EnvironmentFor("999999999999") != "dev" {
		t.Errorf("default environment wrong")
	}
}

func TestLoadDryRunExplicitFalse(t *testing.T) {
	setEnv(t, map[string]string{
		"DEFAULT_ENVIRONMENT": "dev",
		"LAMBDA_ACCOUNT_ID":   "111111111111",
		"DRY_RUN":             "false",
	})
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DryRun {
		t.Error("DRY_RUN=false should disable dry run")
	}
}

func TestLoadMissingRequired(t *testing.T) {
	t.Setenv("DEFAULT_ENVIRONMENT", "")
	t.Setenv("LAMBDA_ACCOUNT_ID", "")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when required env vars missing")
	}
}

func TestLoadCrossAccountRoles(t *testing.T) {
	setEnv(t, map[string]string{
		"DEFAULT_ENVIRONMENT": "dev",
		"LAMBDA_ACCOUNT_ID":   "111111111111",
		"CROSS_ACCOUNT_ROLES": "arn:aws:iam::333333333333:role/TagPipelineRole:333333333333",
	})
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	arn, ok := c.RoleForAccount("333333333333")
	if !ok || arn != "arn:aws:iam::333333333333:role/TagPipelineRole" {
		t.Errorf("RoleForAccount = %q %v", arn, ok)
	}
	if _, ok := c.RoleForAccount("444444444444"); ok {
		t.Error("unallowlisted account must not resolve a role")
	}
}

func TestLoadBadEntries(t *testing.T) {
	setEnv(t, map[string]string{
		"DEFAULT_ENVIRONMENT":  "dev",
		"LAMBDA_ACCOUNT_ID":    "111111111111",
		"ACCOUNT_ENVIRONMENTS": "no-equals-sign",
	})
	if _, err := Load(); err == nil {
		t.Fatal("expected error for malformed ACCOUNT_ENVIRONMENTS")
	}
}

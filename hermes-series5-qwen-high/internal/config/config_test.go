package config

import "testing"

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load([]byte(`{"environments":{"dev":["111111111111"],"prod":["222222222222"]}}`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.IsDryRun() {
		t.Error("dry_run must default to true")
	}
	if cfg.Concurrency != DefaultConcurrency {
		t.Errorf("concurrency = %d, want %d", cfg.Concurrency, DefaultConcurrency)
	}
	if cfg.DefaultManagedBy != DefaultManagedBy {
		t.Errorf("default_managedby = %q", cfg.DefaultManagedBy)
	}
	if len(cfg.RequiredTags) != 2 || cfg.RequiredTags[0] != "managedby" || cfg.RequiredTags[1] != "createdby" {
		t.Errorf("required_tags = %v", cfg.RequiredTags)
	}
	if env, ok := cfg.EnvironmentFor("222222222222"); !ok || env != "prod" {
		t.Errorf("EnvironmentFor(222) = %q,%v", env, ok)
	}
	if _, ok := cfg.EnvironmentFor("333333333333"); ok {
		t.Error("unmapped account must not resolve")
	}
}

func TestEmptyConfigRejected(t *testing.T) {
	if _, err := Load(nil); err == nil {
		t.Fatal("expected error for empty environments mapping")
	}
}

func TestDuplicateAccountAcrossEnvironments(t *testing.T) {
	_, err := Load([]byte(`{"environments":{"dev":["111111111111"],"prod":["111111111111"]}}`))
	if err == nil {
		t.Fatal("expected error for account in two environments")
	}
}

func TestRoleARNMustMatchAccount(t *testing.T) {
	_, err := Load([]byte(`{
		"environments": {"dev": ["111111111111"]},
		"cross_account_roles": {"111111111111": "arn:aws:iam::222222222222:role/X"}
	}`))
	if err == nil {
		t.Fatal("expected error when role ARN account differs from mapping key")
	}
}

func TestRoleForUnmappedAccountRejected(t *testing.T) {
	_, err := Load([]byte(`{
		"environments": {"dev": ["111111111111"]},
		"cross_account_roles": {"999999999999": "arn:aws:iam::999999999999:role/X"}
	}`))
	if err == nil {
		t.Fatal("expected error for role on unmapped account")
	}
}

func TestMalformedJSON(t *testing.T) {
	if _, err := Load([]byte(`{oops`)); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestRoleARNFor(t *testing.T) {
	cfg, err := Load([]byte(`{
		"environments": {"qa": ["222222222222"]},
		"cross_account_roles": {"222222222222": "arn:aws:iam::222222222222:role/OrgAccess"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	arn, ok := cfg.RoleARNFor("222222222222")
	if !ok || arn != "arn:aws:iam::222222222222:role/OrgAccess" {
		t.Errorf("RoleARNFor = %q,%v", arn, ok)
	}
	if _, ok := cfg.RoleARNFor("111111111111"); ok {
		t.Error("unlisted account must have no role")
	}
}

func TestConcurrencyBounds(t *testing.T) {
	if _, err := Load([]byte(`{"environments":{"dev":["111111111111"]},"concurrency":999}`)); err == nil {
		t.Fatal("expected error for excessive concurrency")
	}
}

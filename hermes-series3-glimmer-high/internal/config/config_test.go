package config

import "testing"

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaultsDryRunTrue(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"ACCOUNT_ENV_MAPPING": `{"111122223333":"dev"}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Fatal("DRY_RUN must default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Fatalf("MaxConcurrency = %d, want 5", cfg.MaxConcurrency)
	}
	arn, err := cfg.RoleARNFor("111122223333")
	if err != nil {
		t.Fatal(err)
	}
	if want := "arn:aws:sts::111122223333:role/TagComplianceRole"; arn != want {
		t.Fatalf("RoleARNFor = %q, want %q", arn, want)
	}
}

func TestExplicitDryRunFalse(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"ACCOUNT_ENV_MAPPING": `{"111122223333":"qa"}`,
		"DRY_RUN":             "false",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DryRun {
		t.Fatal("DRY_RUN=false must disable dry-run")
	}
}

func TestValidationRejectsBadEnvAndAccount(t *testing.T) {
	for name, mapping := range map[string]string{
		"bad env":       `{"111122223333":"staging"}`,
		"short account": `{"111":"dev"}`,
		"empty":         `{}`,
		"not json":      `{oops`,
	} {
		if _, err := FromEnv(envFrom(map[string]string{"ACCOUNT_ENV_MAPPING": mapping})); err == nil {
			t.Fatalf("%s: expected error, got none", name)
		}
	}
	if _, err := FromEnv(envFrom(map[string]string{})); err == nil {
		t.Fatal("missing ACCOUNT_ENV_MAPPING must error")
	}
}

func TestRoleARNForRejectsUnmappedAndMismatched(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"ACCOUNT_ENV_MAPPING": `{"111122223333":"prod"}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.RoleARNFor("999988887777"); err == nil {
		t.Fatal("unmapped account must be rejected")
	}
	_, err = FromEnv(envFrom(map[string]string{
		"ACCOUNT_ENV_MAPPING": `{"111122223333":"prod"}`,
		"ROLE_ARN_MAPPING":    `{"111122223333":"arn:aws:sts::222233334444:role/TagComplianceRole"}`,
	}))
	if err == nil {
		t.Fatal("role ARN for a different account must be rejected")
	}
	_, err = FromEnv(envFrom(map[string]string{
		"ACCOUNT_ENV_MAPPING": `{"111122223333":"prod"}`,
		"ROLE_ARN_MAPPING":    `{"999988887777":"arn:aws:sts::999988887777:role/TagComplianceRole"}`,
	}))
	if err == nil {
		t.Fatal("ROLE_ARN_MAPPING for an unmapped account must be rejected")
	}
}

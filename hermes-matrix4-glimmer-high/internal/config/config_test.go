package config

import "testing"

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestFromEnvDryRunDefaultsTrue(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"MANAGED_BY":                   "platform-team",
		"ENVIRONMENT_ACCOUNT_MAPPINGS": `{"111122223333":"dev"}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Fatal("DRY_RUN unset must default to true")
	}
	if env, ok := cfg.EnvironmentFor("111122223333"); !ok || env != "dev" {
		t.Fatalf("env mapping = %q %v", env, ok)
	}
}

func TestFromEnvDryRunFalseAndRoleMapping(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"DRY_RUN":                      "false",
		"MANAGED_BY":                   "platform-team",
		"EXECUTION_ACCOUNT_ID":         "999900001111",
		"ENVIRONMENT_ACCOUNT_MAPPINGS": `{"111122223333":"prod"}`,
		"ROLE_ACCOUNT_MAPPINGS":        `{"111122223333":"arn:aws:iam::111122223333:role/TagCompliance"}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DryRun {
		t.Fatal("DRY_RUN=false must disable dry-run")
	}
	if !cfg.NeedsAssumeRole("111122223333") || cfg.NeedsAssumeRole("999900001111") {
		t.Fatal("NeedsAssumeRole wrong")
	}
}

func TestFromEnvRejectsBadInput(t *testing.T) {
	cases := []map[string]string{
		{"MANAGED_BY": "x", "ENVIRONMENT_ACCOUNT_MAPPINGS": `{"111122223333":"staging"}`},
		{"MANAGED_BY": "x", "ENVIRONMENT_ACCOUNT_MAPPINGS": `not-json`},
		{"MANAGED_BY": "x", "ROLE_ACCOUNT_MAPPINGS": `{"111122223333":"not-an-arn"}`},
		{"ENVIRONMENT_ACCOUNT_MAPPINGS": `{"111122223333":"dev"}`}, // no MANAGED_BY
		{"MANAGED_BY": "x", "DRY_RUN": "maybe"},
	}
	for i, m := range cases {
		if _, err := FromEnv(envFrom(m)); err == nil {
			t.Fatalf("case %d: expected error, got none", i)
		}
	}
}

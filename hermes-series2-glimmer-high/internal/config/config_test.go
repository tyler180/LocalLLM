package config

import "testing"

func getenvFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadFromEnvDefaultsDryRun(t *testing.T) {
	cfg, err := LoadFromEnv(getenvFrom(nil))
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if !cfg.DryRun {
		t.Error("DRY_RUN must default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("MaxConcurrency = %d, want 5", cfg.MaxConcurrency)
	}
}

func TestLoadFromEnvMappings(t *testing.T) {
	cfg, err := LoadFromEnv(getenvFrom(map[string]string{
		"DRY_RUN":                    "false",
		"TAG_ENVIRONMENT_BY_ACCOUNT": `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`,
		"TAG_ROLE_BY_ACCOUNT":        `{"222222222222":"arn:aws:iam::222222222222:role/tag-compliance"}`,
		"TAG_OWN_ACCOUNT_ID":         "111111111111",
		"TAG_MANAGED_BY":             "platform",
	}))
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.DryRun || cfg.ManagedBy != "platform" {
		t.Errorf("cfg = %+v", cfg)
	}
	if env, ok := cfg.EnvironmentFor("333333333333"); !ok || env != "prod" {
		t.Errorf("EnvironmentFor = %q,%v", env, ok)
	}
	if _, ok := cfg.RoleFor("111111111111"); ok {
		t.Error("own account must not need a role entry")
	}
}

func TestLoadFromEnvRejectsBadValues(t *testing.T) {
	cases := []map[string]string{
		{"DRY_RUN": "maybe"},
		{"TAG_ENVIRONMENT_BY_ACCOUNT": `{"111111111111":"staging"}`},
		{"TAG_ENVIRONMENT_BY_ACCOUNT": `{"notanaccount":"dev"}`},
		{"TAG_ROLE_BY_ACCOUNT": `{"111111111111":"not-an-arn"}`},
		{"TAG_MAX_CONCURRENCY": "0"},
	}
	for i, m := range cases {
		if _, err := LoadFromEnv(getenvFrom(m)); err == nil {
			t.Errorf("case %d (%v): expected error", i, m)
		}
	}
}

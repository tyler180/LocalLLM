package config

import "testing"

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := LoadFromEnv(envMap(map[string]string{
		"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev","222222222222":"prod"}`,
	}))
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if !cfg.DryRun {
		t.Error("DryRun = false, want true by default")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("MaxConcurrency = %d, want 5", cfg.MaxConcurrency)
	}
	if cfg.ManagedBy != "platform-team" {
		t.Errorf("ManagedBy = %q", cfg.ManagedBy)
	}
	if env, ok := cfg.EnvironmentFor("222222222222"); !ok || env != "prod" {
		t.Errorf("EnvironmentFor(222) = %q,%v", env, ok)
	}
}

func TestLoadDryRunOptOut(t *testing.T) {
	cfg, err := LoadFromEnv(envMap(map[string]string{
		"DRY_RUN":                   "false",
		"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
	}))
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.DryRun {
		t.Error("DryRun = true despite DRY_RUN=false")
	}
}

func TestLoadCrossAccountRoles(t *testing.T) {
	cfg, err := LoadFromEnv(envMap(map[string]string{
		"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
		"CROSS_ACCOUNT_ROLES_JSON":  `{"111111111111":"arn:aws:iam::111111111111:role/TagPipeline"}`,
	}))
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	arn, ok := cfg.RoleARNFor("111111111111")
	if !ok || arn != "arn:aws:iam::111111111111:role/TagPipeline" {
		t.Errorf("RoleARNFor = %q,%v", arn, ok)
	}
	if _, ok := cfg.RoleARNFor("999999999999"); ok {
		t.Error("unallowlisted account returned a role")
	}
}

func TestInvalidConfigs(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"no accounts", map[string]string{}},
		{"bad env value", map[string]string{"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"stage"}`}},
		{"bad json", map[string]string{"ACCOUNT_ENVIRONMENTS_JSON": `{`}},
		{"bad account id", map[string]string{"ACCOUNT_ENVIRONMENTS_JSON": `{"123":"dev"}`}},
		{"role wrong account", map[string]string{
			"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
			"CROSS_ACCOUNT_ROLES_JSON":  `{"111111111111":"arn:aws:iam::222222222222:role/X"}`,
		}},
		{"role not arn", map[string]string{
			"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
			"CROSS_ACCOUNT_ROLES_JSON":  `{"111111111111":"TagPipeline"}`,
		}},
		{"bad concurrency", map[string]string{
			"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
			"MAX_CONCURRENCY":           "0",
		}},
		{"bad dry run", map[string]string{
			"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
			"DRY_RUN":                   "maybe",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFromEnv(envMap(tc.env)); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

package config

import "testing"

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestFromEnvDefaultsDryRun(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"MANAGED_BY":           "tag-compliance",
		"ACCOUNT_ENVIRONMENTS": `{"111111111111":"dev"}`,
		"TRUSTED_ROLES":        `{"111111111111":"arn:aws:iam::111111111111:role/TagCompliance"}`,
	}))
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if !cfg.DryRun {
		t.Error("dry run should default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("max concurrency = %d, want 5", cfg.MaxConcurrency)
	}
	if got, ok := cfg.EnvironmentFor("111111111111"); !ok || got != "dev" {
		t.Errorf("environment = %q ok=%v", got, ok)
	}
}

func TestFromEnvExplicitEnforce(t *testing.T) {
	cfg, err := FromEnv(envFrom(map[string]string{
		"DRY_RUN":              "false",
		"MANAGED_BY":           "platform-team",
		"ACCOUNT_ENVIRONMENTS": `{"111111111111":"prod","222222222222":"qa"}`,
		"TRUSTED_ROLES":        `{"111111111111":"arn:aws:iam::111111111111:role/R","222222222222":"arn:aws:iam::222222222222:role/R"}`,
		"MAX_CONCURRENCY":      "3",
	}))
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if cfg.DryRun || cfg.MaxConcurrency != 3 {
		t.Errorf("dry=%v conc=%d", cfg.DryRun, cfg.MaxConcurrency)
	}
}

func TestFromEnvValidation(t *testing.T) {
	bad := []map[string]string{
		{"MANAGED_BY": "x", "ACCOUNT_ENVIRONMENTS": `{"111111111111":"staging"}`, "TRUSTED_ROLES": `{"111111111111":"arn:aws:iam::111111111111:role/R"}`},
		{"MANAGED_BY": "x", "ACCOUNT_ENVIRONMENTS": `{"123":"dev"}`, "TRUSTED_ROLES": `{"123":"arn:aws:iam::123:role/R"}`},
		{"ACCOUNT_ENVIRONMENTS": `{"111111111111":"dev"}`, "TRUSTED_ROLES": `{"111111111111":"arn:aws:iam::111111111111:role/R"}`}, // no MANAGED_BY
		{"MANAGED_BY": "x", "ACCOUNT_ENVIRONMENTS": `{"111111111111":"dev"}`, "TRUSTED_ROLES": `{"111111111111":"not-an-arn"}`},
		{"MANAGED_BY": "x", "ACCOUNT_ENVIRONMENTS": `not json`, "TRUSTED_ROLES": `{"111111111111":"arn:aws:iam::111111111111:role/R"}`},
	}
	for i, m := range bad {
		if _, err := FromEnv(envFrom(m)); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
}

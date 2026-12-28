package config

import "testing"

func getenvFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaultsDryRun(t *testing.T) {
	cfg, err := LoadFrom(getenvFrom(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Fatal("DryRun should default to true")
	}
	if cfg.ManagedBy != "tag-compliance" || cfg.MaxConcurrency != 5 {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoadMaps(t *testing.T) {
	cfg, err := LoadFrom(getenvFrom(map[string]string{
		"DRY_RUN":             "false",
		"ACCOUNT_ENV_MAP":     `{"111122223333":"dev","222233334444":"qa","333344445555":"prod"}`,
		"CROSS_ACCOUNT_ROLES": `{"111122223333":"arn:aws:iam::111122223333:role/TagComplianceRole"}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DryRun {
		t.Fatal("DryRun should be false")
	}
	if env, ok := cfg.EnvironmentFor("222233334444"); !ok || env != "qa" {
		t.Fatalf("env = %q ok=%v", env, ok)
	}
	if _, ok := cfg.RoleFor("222233334444"); ok {
		t.Fatal("222233334444 should not be allowlisted")
	}
}

func TestLoadRejectsBadInput(t *testing.T) {
	cases := []map[string]string{
		{"ACCOUNT_ENV_MAP": `{"111122223333":"staging"}`},
		{"ACCOUNT_ENV_MAP": `{"123":"dev"}`},
		{"ACCOUNT_ENV_MAP": `not-json`},
		{"CROSS_ACCOUNT_ROLES": `{"111122223333":"arn:aws:iam::999988887777:role/Other"}`},
		{"DRY_RUN": "yes"},
	}
	for _, m := range cases {
		if _, err := LoadFrom(getenvFrom(m)); err == nil {
			t.Fatalf("expected error for %v", m)
		}
	}
}

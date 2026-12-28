package config

import "testing"

func envMap(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func baseEnv() map[string]string {
	return map[string]string{
		"TAG_ACCOUNT_ENV":   "111111111111=dev,222222222222=prod",
		"TAG_ALLOWED_ROLES": "111111111111=arn:aws:iam::111111111111:role/tagger;222222222222=arn:aws:iam::222222222222:role/tagger",
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(envMap(baseEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !c.DryRun {
		t.Error("dry run must default to true")
	}
	if c.MaxConcurrency != 5 {
		t.Errorf("max concurrency default = %d, want 5", c.MaxConcurrency)
	}
	if len(c.RequiredTags) != 2 {
		t.Errorf("required tags = %v", c.RequiredTags)
	}
}

func TestLoadAccountEnvAndRoles(t *testing.T) {
	c, err := Load(envMap(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if env, ok := c.EnvironmentFor("111111111111"); !ok || env != "dev" {
		t.Errorf("111111111111 -> %q,%v want dev", env, ok)
	}
	if env, ok := c.EnvironmentFor("222222222222"); !ok || env != "prod" {
		t.Errorf("222222222222 -> %q,%v want prod", env, ok)
	}
	if _, ok := c.EnvironmentFor("999999999999"); ok {
		t.Error("unmapped account should not resolve")
	}
	roles := c.AllowedRoleFor("222222222222")
	if len(roles) != 1 || roles[0] != "arn:aws:iam::222222222222:role/tagger" {
		t.Errorf("roles = %v", roles)
	}
}

func TestLoadMultipleRolesPerAccount(t *testing.T) {
	e := baseEnv()
	e["TAG_ALLOWED_ROLES"] = "111111111111=arn:aws:iam::111111111111:role/a,arn:aws:iam::111111111111:role/b;222222222222=arn:aws:iam::222222222222:role/c"
	c, err := Load(envMap(e))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.AllowedRoleFor("111111111111"); len(got) != 2 {
		t.Errorf("want 2 roles, got %v", got)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		mut  func(map[string]string)
	}{
		{"no accounts", func(e map[string]string) { e["TAG_ACCOUNT_ENV"] = "" }},
		{"unknown env", func(e map[string]string) { e["TAG_ACCOUNT_ENV"] = "111111111111=staging" }},
		{"concurrency above bound", func(e map[string]string) { e["TAG_MAX_CONCURRENCY"] = "6" }},
		{"concurrency zero", func(e map[string]string) { e["TAG_MAX_CONCURRENCY"] = "0" }},
		{"bad dry run bool", func(e map[string]string) { e["TAG_DRY_RUN"] = "maybe" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := baseEnv()
			tc.mut(e)
			if _, err := Load(envMap(e)); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestLoadDryRunOverride(t *testing.T) {
	e := baseEnv()
	e["TAG_DRY_RUN"] = "false"
	c, err := Load(envMap(e))
	if err != nil {
		t.Fatal(err)
	}
	if c.DryRun {
		t.Error("TAG_DRY_RUN=false must disable dry run")
	}
}

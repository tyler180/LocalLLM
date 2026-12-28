package config

import "testing"

func baseEnv() map[string]string {
	return map[string]string{
		"TAG_HUB_ACCOUNT_ID":  "111111111111",
		"TAG_ACCOUNT_ENV_MAP": `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`,
		"TAG_MEMBER_ROLES":    `{"222222222222":"arn:aws:iam::222222222222:role/tag-writer"}`,
		"TAG_MANAGEDBY_VALUE": "platform-team",
		"TAG_DRY_RUN":         "false",
		"TAG_MAX_CONCURRENCY": "5",
		"TAG_MAX_RETRIES":     "3",
	}
}

func envFunc(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := LoadFromEnv(envFunc(map[string]string{}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.DryRun {
		t.Error("dry run must default to true")
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("MaxConcurrency = %d, want 5", cfg.MaxConcurrency)
	}
	if cfg.MaxRetries != 3 {
		t.Errorf("MaxRetries = %d, want 3", cfg.MaxRetries)
	}
}

func TestLoadFull(t *testing.T) {
	cfg, err := LoadFromEnv(envFunc(baseEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DryRun {
		t.Error("DryRun should be false")
	}
	if len(cfg.AccountEnv) != 3 || cfg.AccountEnv["333333333333"] != "prod" {
		t.Errorf("AccountEnv = %v", cfg.AccountEnv)
	}
	if cfg.MemberRoles["222222222222"] == "" {
		t.Errorf("MemberRoles = %v", cfg.MemberRoles)
	}
	if cfg.HubAccountID != "111111111111" {
		t.Errorf("HubAccountID = %q", cfg.HubAccountID)
	}
}

func TestLoadRejectsInvalidEnvValue(t *testing.T) {
	env := baseEnv()
	env["TAG_ACCOUNT_ENV_MAP"] = `{"111111111111":"staging"}`
	if _, err := LoadFromEnv(envFunc(env)); err == nil {
		t.Error("expected error for non dev/qa/prod environment")
	}
}

func TestLoadRejectsBadJSON(t *testing.T) {
	env := baseEnv()
	env["TAG_ACCOUNT_ENV_MAP"] = `{not json`
	if _, err := LoadFromEnv(envFunc(env)); err == nil {
		t.Error("expected error for malformed JSON")
	}
}

func TestLoadRejectsBadConcurrency(t *testing.T) {
	env := baseEnv()
	env["TAG_MAX_CONCURRENCY"] = "0"
	if _, err := LoadFromEnv(envFunc(env)); err == nil {
		t.Error("expected error for concurrency 0")
	}
	env["TAG_MAX_CONCURRENCY"] = "abc"
	if _, err := LoadFromEnv(envFunc(env)); err == nil {
		t.Error("expected error for non-numeric concurrency")
	}
}

func TestLoadRequiresManagedBy(t *testing.T) {
	// Default value applies when the variable is unset.
	env := baseEnv()
	delete(env, "TAG_MANAGEDBY_VALUE")
	cfg, err := LoadFromEnv(envFunc(env))
	if err != nil {
		t.Fatalf("default managedby should apply: %v", err)
	}
	if cfg.ManagedBy != "platform-team" {
		t.Errorf("ManagedBy = %q, want default platform-team", cfg.ManagedBy)
	}
	// Whitespace-only is treated as unset (trimmed), so the default applies
	// rather than erroring.
	env2 := baseEnv()
	env2["TAG_MANAGEDBY_VALUE"] = "   "
	if _, err := LoadFromEnv(envFunc(env2)); err != nil {
		t.Errorf("whitespace-only managedby should fall back to default: %v", err)
	}
	// An explicit value overrides the default.
	env3 := baseEnv()
	env3["TAG_MANAGEDBY_VALUE"] = "sre-group"
	cfg3, err := LoadFromEnv(envFunc(env3))
	if err != nil {
		t.Fatal(err)
	}
	if cfg3.ManagedBy != "sre-group" {
		t.Errorf("ManagedBy = %q, want sre-group", cfg3.ManagedBy)
	}
}

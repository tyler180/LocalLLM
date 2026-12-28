package config

import (
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		EnvAccountEnvironments: `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`,
		EnvManagedBy:           "tag-compliance-pipeline",
	}
}

func TestLoadFromMapDefaults(t *testing.T) {
	cfg, err := LoadFromMap(validEnv())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.DryRun {
		t.Error("DryRun must default to true")
	}
	if cfg.MaxConcurrency != DefaultMaxConcurrency {
		t.Errorf("MaxConcurrency = %d, want %d", cfg.MaxConcurrency, DefaultMaxConcurrency)
	}
	if cfg.MaxConcurrency != 5 {
		t.Errorf("default concurrency must be 5, got %d", cfg.MaxConcurrency)
	}
	if cfg.DedupTTL != DefaultDedupTTL {
		t.Errorf("DedupTTL = %v, want %v", cfg.DedupTTL, DefaultDedupTTL)
	}
	if cfg.AssumeRoleSession != DefaultAssumeRoleSession {
		t.Errorf("AssumeRoleSession = %q", cfg.AssumeRoleSession)
	}
	if len(cfg.AccountEnvironments) != 3 {
		t.Errorf("AccountEnvironments = %v", cfg.AccountEnvironments)
	}
}

func TestLoadFromMapOverrides(t *testing.T) {
	env := validEnv()
	env[EnvDryRun] = "false"
	env[EnvMaxConcurrency] = "10"
	env[EnvDedupTTLSeconds] = "60"
	env[EnvDedupMaxEntries] = "500"
	env[EnvAssumeRoleSession] = "custom-session"
	env[EnvAssumeRoleExternalID] = "ext-123"

	cfg, err := LoadFromMap(env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DryRun {
		t.Error("DryRun should be false")
	}
	if cfg.MaxConcurrency != 10 {
		t.Errorf("MaxConcurrency = %d", cfg.MaxConcurrency)
	}
	if cfg.DedupTTL != 60*time.Second {
		t.Errorf("DedupTTL = %v", cfg.DedupTTL)
	}
	if cfg.DedupMaxEntries != 500 {
		t.Errorf("DedupMaxEntries = %d", cfg.DedupMaxEntries)
	}
	if cfg.AssumeRoleSession != "custom-session" || cfg.AssumeRoleExternalID != "ext-123" {
		t.Errorf("session/external id not applied: %+v", cfg)
	}
}

func TestLoadFromMapRejectsInvalid(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]string)
		want   string
	}{
		{"missing managedby", func(e map[string]string) { delete(e, EnvManagedBy) }, "TAG_MANAGEDBY"},
		{"missing environments", func(e map[string]string) { delete(e, EnvAccountEnvironments) }, "TAG_ACCOUNT_ENVIRONMENTS"},
		{"bad environment value", func(e map[string]string) {
			e[EnvAccountEnvironments] = `{"111111111111":"staging"}`
		}, "staging"},
		{"bad json environments", func(e map[string]string) {
			e[EnvAccountEnvironments] = `{not json`
		}, "TAG_ACCOUNT_ENVIRONMENTS"},
		{"role without allowlist", func(e map[string]string) {
			e[EnvAccountRoles] = `{"111111111111":"arn:aws:iam::111111111111:role/Tagger"}`
		}, "allowed role patterns"},
		{"role not matching allowlist", func(e map[string]string) {
			e[EnvAccountRoles] = `{"111111111111":"arn:aws:iam::111111111111:role/Rogue"}`
			e[EnvAllowedRolePatterns] = `["arn:aws:iam::*:role/Tagger"]`
		}, "does not match"},
		{"role for unmapped account", func(e map[string]string) {
			e[EnvAccountRoles] = `{"999999999999":"arn:aws:iam::999999999999:role/Tagger"}`
			e[EnvAllowedRolePatterns] = `["arn:aws:iam::*:role/Tagger"]`
		}, "no environment mapping"},
		{"zero concurrency", func(e map[string]string) { e[EnvMaxConcurrency] = "0" }, "between 1 and 1000"},
		{"negative dedup ttl", func(e map[string]string) { e[EnvDedupTTLSeconds] = "-5" }, "must be positive"},
		{"bad bool", func(e map[string]string) { e[EnvDryRun] = "maybe" }, "TAG_DRY_RUN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			tc.mutate(env)
			_, err := LoadFromMap(env)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestRoleAllowlist(t *testing.T) {
	env := validEnv()
	env[EnvAccountRoles] = `{"111111111111":"arn:aws:iam::111111111111:role/OrgTagger"}`
	env[EnvAllowedRolePatterns] = `["arn:aws:iam::*:role/Org*"]`
	cfg, err := LoadFromMap(env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	role, ok := cfg.RoleFor("111111111111")
	if !ok || role != "arn:aws:iam::111111111111:role/OrgTagger" {
		t.Errorf("RoleFor = %q, %v", role, ok)
	}
	if !cfg.RoleAllowed(role) {
		t.Error("configured role must pass allowlist")
	}
	if cfg.RoleAllowed("arn:aws:iam::111111111111:role/Other") {
		t.Error("unrelated role must not pass allowlist")
	}
}

func TestEnvironmentFor(t *testing.T) {
	cfg, err := LoadFromMap(validEnv())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if e, ok := cfg.EnvironmentFor("222222222222"); !ok || e != "qa" {
		t.Errorf("EnvironmentFor(222) = %q, %v", e, ok)
	}
	if _, ok := cfg.EnvironmentFor("444444444444"); ok {
		t.Error("unmapped account must not resolve")
	}
}

func TestValidEnvironmentsSet(t *testing.T) {
	want := map[string]bool{"dev": true, "qa": true, "prod": true}
	if len(ValidEnvironments) != len(want) {
		t.Fatalf("ValidEnvironments = %v", ValidEnvironments)
	}
	for _, e := range ValidEnvironments {
		if !want[e] {
			t.Errorf("unexpected environment %q", e)
		}
	}
}

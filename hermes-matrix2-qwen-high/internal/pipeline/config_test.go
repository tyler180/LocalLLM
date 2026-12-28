package pipeline_test

import (
	"testing"

	"tag-compliance/internal/pipeline"
)

func TestConfigDefaults(t *testing.T) {
	cfg, err := pipeline.ConfigFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.DryRun {
		t.Error("dry-run must default to true")
	}
	if cfg.MaxInFlight != 5 {
		t.Errorf("MaxInFlight = %d, want 5", cfg.MaxInFlight)
	}
	if cfg.MaxRetries != 3 {
		t.Errorf("MaxRetries = %d, want 3", cfg.MaxRetries)
	}
	if len(cfg.RequiredTags) != 2 || cfg.RequiredTags[0] != "managedby" || cfg.RequiredTags[1] != "createdby" {
		t.Errorf("RequiredTags = %v, want [managedby createdby]", cfg.RequiredTags)
	}
	if cfg.RoleArnTemplate != pipeline.DefaultRoleArnTemplate {
		t.Errorf("RoleArnTemplate = %q", cfg.RoleArnTemplate)
	}
}

func TestConfigFullEnvironment(t *testing.T) {
	env := map[string]string{
		"ENV_ACCOUNT_MAP":    `{"111111111111":"dev","222222222222":"qa"}`,
		"REQUIRED_TAGS":      "managedby,createdby,environment",
		"MANAGEDBY_DEFAULT":  "platform-team",
		"DRY_RUN":            "false",
		"ALLOWED_ROLE_NAMES": "tag-compliance-access, tag-admin",
		"ROLE_ARN_TEMPLATE":  "arn:aws-us-gov:iam::{account}:role/{role}",
		"SELF_ACCOUNT_ID":    "111111111111",
		"MAX_INFLIGHT":       "3",
		"MAX_RETRIES":        "5",
	}
	cfg, err := pipeline.ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DryRun {
		t.Error("DRY_RUN=false must disable dry-run")
	}
	if len(cfg.EnvAccountMap) != 2 || cfg.EnvAccountMap["222222222222"] != "qa" {
		t.Errorf("EnvAccountMap = %v", cfg.EnvAccountMap)
	}
	if len(cfg.AllowedRoleNames) != 2 || cfg.AllowedRoleNames[1] != "tag-admin" {
		t.Errorf("AllowedRoleNames = %v (CSV trimming failed?)", cfg.AllowedRoleNames)
	}
	if cfg.MaxInFlight != 3 || cfg.MaxRetries != 5 {
		t.Errorf("MaxInFlight=%d MaxRetries=%d", cfg.MaxInFlight, cfg.MaxRetries)
	}
	if cfg.SelfAccountID != "111111111111" {
		t.Errorf("SelfAccountID = %q", cfg.SelfAccountID)
	}
}

func TestConfigRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"bad env map json", map[string]string{"ENV_ACCOUNT_MAP": "not-json"}},
		{"unknown environment", map[string]string{"ENV_ACCOUNT_MAP": `{"111111111111":"staging"}`}},
		{"bad dry run", map[string]string{"DRY_RUN": "maybe"}},
		{"template missing placeholders", map[string]string{"ROLE_ARN_TEMPLATE": "arn:aws:iam::123456789012:role/fixed"}},
		{"zero max inflight", map[string]string{"MAX_INFLIGHT": "0"}},
		{"negative retries", map[string]string{"MAX_RETRIES": "-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pipeline.ConfigFromEnv(func(k string) string { return tc.env[k] }); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
}

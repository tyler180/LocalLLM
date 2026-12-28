package config

import (
	"os"
	"testing"
)

func withEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoadDefaults(t *testing.T) {
	withEnv(t, map[string]string{
		"TAGPIPE_ACCOUNT_ENV":    `{"111111111111":"dev"}`,
		"TAGPIPE_ROLE_ALLOWLIST": `{"111111111111":{"role_name":"OrgAccessRole"}}`,
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.DryRun {
		t.Error("dry run must default to true")
	}
	if c.MaxConcurrency != MaxConcurrencyCap {
		t.Errorf("max concurrency = %d", c.MaxConcurrency)
	}
	if env, _ := c.Environment("111111111111"); env != "dev" {
		t.Error("environment mapping failed")
	}
}

func TestLoadClampsConcurrency(t *testing.T) {
	withEnv(t, map[string]string{
		"TAGPIPE_ACCOUNT_ENV":     `{"111111111111":"dev"}`,
		"TAGPIPE_MAX_CONCURRENCY": "99",
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxConcurrency != MaxConcurrencyCap {
		t.Errorf("expected cap %d, got %d", MaxConcurrencyCap, c.MaxConcurrency)
	}
}

func TestLoadDryRunFalse(t *testing.T) {
	withEnv(t, map[string]string{
		"TAGPIPE_ACCOUNT_ENV": `{"111111111111":"dev"}`,
		"TAGPIPE_DRY_RUN":     "false",
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DryRun {
		t.Error("dry run should be false")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []map[string]string{
		{"TAGPIPE_ACCOUNT_ENV": `{}`}, // no mappings
		{"TAGPIPE_ACCOUNT_ENV": `{"1":"dev"}`, "TAGPIPE_REQUIRED_TAGS": "managedby"},
		{"TAGPIPE_ACCOUNT_ENV": `{"1":"dev"}`, "TAGPIPE_REQUIRED_TAGS": "createdby"},
		{"TAGPIPE_ACCOUNT_ENV": `not json`},
		{"TAGPIPE_ACCOUNT_ENV": `{"1":"dev"}`, "TAGPIPE_ROLE_ALLOWLIST": `{"1":{"role_name":""}}`},
	}
	for i, kv := range cases {
		for _, k := range []string{
			"TAGPIPE_DRY_RUN", "TAGPIPE_MAX_CONCURRENCY", "TAGPIPE_ACCOUNT_ENV",
			"TAGPIPE_ROLE_ALLOWLIST", "TAGPIPE_REQUIRED_TAGS", "TAGPIPE_MANAGEDBY",
			"TAGPIPE_RETRY_ATTEMPTS",
		} {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
		withEnv(t, kv)
		if _, err := Load(); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

func TestLoadInvalidBool(t *testing.T) {
	withEnv(t, map[string]string{
		"TAGPIPE_ACCOUNT_ENV": `{"1":"dev"}`,
		"TAGPIPE_DRY_RUN":     "maybe",
	})
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid bool")
	}
}

func TestMain(m *testing.M) {
	// Ensure ambient TAGPIPE_* vars don't leak into default tests.
	for _, k := range []string{
		"TAGPIPE_DRY_RUN", "TAGPIPE_MAX_CONCURRENCY", "TAGPIPE_ACCOUNT_ENV",
		"TAGPIPE_ROLE_ALLOWLIST", "TAGPIPE_REQUIRED_TAGS", "TAGPIPE_MANAGEDBY",
		"TAGPIPE_RETRY_ATTEMPTS",
	} {
		os.Unsetenv(k)
	}
	os.Exit(m.Run())
}

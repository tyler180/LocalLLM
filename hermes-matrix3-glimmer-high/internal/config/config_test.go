package config

import "testing"

func TestValidateEnvironmentAndRoles(t *testing.T) {
	cfg := Config{
		DryRun: true, ManagedBy: "tag-compliance",
		Environments: map[string]string{"111111111111": "dev", "222222222222": "qa", "333333333333": "prod"},
		RoleARNs:     map[string]string{"111111111111": "arn:aws:iam::111111111111:role/TagCompliance"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	bad := cfg
	bad.Environments = map[string]string{"111111111111": "staging"}
	if err := bad.Validate(); err == nil {
		t.Fatal("staging environment accepted")
	}
	bad2 := cfg
	bad2.RoleARNs = map[string]string{"111111111111": "arn:aws:iam::222222222222:role/Other"}
	if err := bad2.Validate(); err == nil {
		t.Fatal("cross-account role ARN accepted")
	}
	bad3 := cfg
	bad3.MaxConcurrent = 6
	if err := bad3.Validate(); err == nil {
		t.Fatal("concurrency 6 accepted")
	}
}

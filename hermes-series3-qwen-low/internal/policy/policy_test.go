package policy

import "testing"

func baseConfig() *Config {
	return &Config{
		EnvironmentByAccount: map[string]string{
			"111111111111": "dev",
			"333333333333": "prod",
		},
		AllowedEnvironments:      DefaultAllowedEnvironments(),
		ManagedByValue:           "platform-team",
		CrossAccountRoleTemplate: "arn:aws:iam::%s:role/TagComplianceRole",
		CrossAccountAllowlist:    map[string]struct{}{"222222222222": {}},
		MaxConcurrency:           5,
	}
}

func TestValidateAcceptsGoodConfig(t *testing.T) {
	if err := baseConfig().Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejectsBadEnvironments(t *testing.T) {
	c := baseConfig()
	c.EnvironmentByAccount["444444444444"] = "staging"
	if err := c.Validate(); err == nil {
		t.Fatal("expected rejection of staging environment")
	}
}

func TestValidateRejectsEmptyMappings(t *testing.T) {
	c := baseConfig()
	c.EnvironmentByAccount = nil
	if err := c.Validate(); err == nil {
		t.Fatal("expected rejection with no mappings")
	}
}

func TestEnvironmentForAccount(t *testing.T) {
	c := baseConfig()
	if env, err := c.EnvironmentForAccount("333333333333"); err != nil || env != "prod" {
		t.Errorf("got %q, %v", env, err)
	}
	if _, err := c.EnvironmentForAccount("999999999999"); err == nil {
		t.Error("unknown account must error")
	}
}

func TestRoleARNForAccount(t *testing.T) {
	c := baseConfig()
	// Home account: no role assumed.
	if arn, err := c.RoleARNForAccount("111111111111", "111111111111"); err != nil || arn != "" {
		t.Errorf("home account: arn=%q err=%v", arn, err)
	}
	// Allowlisted foreign account: template applies.
	arn, err := c.RoleARNForAccount("111111111111", "222222222222")
	if err != nil || arn != "arn:aws:iam::222222222222:role/TagComplianceRole" {
		t.Errorf("arn=%q err=%v", arn, err)
	}
	// Mapped-but-not-allowlisted account is implicitly governed.
	arn, err = c.RoleARNForAccount("111111111111", "333333333333")
	if err != nil || arn != "arn:aws:iam::333333333333:role/TagComplianceRole" {
		t.Errorf("arn=%q err=%v", arn, err)
	}
	// Unknown account: rejected.
	if _, err := c.RoleARNForAccount("111111111111", "999999999999"); err == nil {
		t.Error("unauthorized account must be rejected")
	}
}

func TestExplicitRoleOverrideWins(t *testing.T) {
	c := baseConfig()
	c.CrossAccountRoleARNs = map[string]string{"222222222222": "arn:aws:iam::222222222222:role/Pinned"}
	arn, err := c.RoleARNForAccount("111111111111", "222222222222")
	if err != nil || arn != "arn:aws:iam::222222222222:role/Pinned" {
		t.Errorf("arn=%q err=%v", arn, err)
	}
}

func TestDesiredTags(t *testing.T) {
	c := baseConfig()
	tags := c.DesiredTags("111111111111", "dev", "assumed-role/R/s")
	if tags["managedby"] != "platform-team" || tags["environment"] != "dev" || tags["createdby"] != "assumed-role/R/s" {
		t.Errorf("tags = %v", tags)
	}
	if len(tags) != len(RequiredTagKeys) {
		t.Errorf("expected %d required keys, got %d", len(RequiredTagKeys), len(tags))
	}
}

package compliance

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func testConfig() Config {
	return Config{
		DryRun: true, ManagedBy: "tag-compliance", CentralAccountID: "999999999999",
		AccountEnvironments: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		AllowedRoles: map[string]string{
			"111111111111": "arn:aws:iam::111111111111:role/TagComplianceRole",
			"222222222222": "arn:aws:iam::222222222222:role/TagComplianceRole",
			"333333333333": "arn:aws:iam::333333333333:role/TagComplianceRole",
		},
	}.WithDefaults()
}

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseRunInstancesMultipleInstances(t *testing.T) {
	ev, err := ParseEvent(loadFixture(t, "ec2_run_instances_multi.json"))
	if err != nil {
		t.Fatalf("ParseEvent: %v", err)
	}
	if ev.AccountID != "111111111111" || ev.Region != "us-east-1" {
		t.Fatalf("account/region = %s/%s", ev.AccountID, ev.Region)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("want 2 resources, got %d: %+v", len(ev.Resources), ev.Resources)
	}
	if ev.Resources[0].Kind != KindEC2Instance || ev.Resources[0].ID != "i-11111111111111111" {
		t.Fatalf("first resource = %+v", ev.Resources[0])
	}
	// AssumedRole: createdby must be the session issuer, not the session ARN.
	if ev.Caller != "arn:aws:iam::111111111111:role/DeployRole" {
		t.Fatalf("caller = %q", ev.Caller)
	}
	if ev.Resources[0].ExistingTags["environment"] != "dev" {
		t.Fatalf("existing tags = %v", ev.Resources[0].ExistingTags)
	}
}

func TestParseEBSAndRDS(t *testing.T) {
	ev, err := ParseEvent(loadFixture(t, "ebs_create_volume.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].Kind != KindEBSVolume || ev.Resources[0].ID != "vol-0123456789abcdef0" {
		t.Fatalf("ebs resources = %+v", ev.Resources)
	}
	if ev.Caller != "arn:aws:iam::222222222222:user/ops" {
		t.Fatalf("caller = %q", ev.Caller)
	}

	ev, err = ParseEvent(loadFixture(t, "rds_create_db_instance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].Kind != KindRDSInstance || ev.Resources[0].ID != "orders-db" {
		t.Fatalf("rds resources = %+v", ev.Resources)
	}
	if ev.Caller != "arn:aws:iam::333333333333:role/DBAdmin" {
		t.Fatalf("rds caller = %q", ev.Caller)
	}
}

func TestParseAutoScalingFlagged(t *testing.T) {
	ev, err := ParseEvent(loadFixture(t, "ec2_run_instances_autoscaling.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !ev.AutoScaling {
		t.Fatal("expected AutoScaling=true")
	}
}

func TestParseMalformedAndUnsupported(t *testing.T) {
	if _, err := ParseEvent([]byte("{not json")); err == nil {
		t.Fatal("expected malformed error")
	}
	// Unsupported event name.
	body := []byte(`{"detail":{"eventName":"TerminateInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/x","accountId":"111111111111"}}}`)
	if _, err := ParseEvent(body); !errors.Is(err, ErrUnsupportedEvent) {
		t.Fatalf("want ErrUnsupportedEvent, got %v", err)
	}
}

func TestPlanTagsPreservesExistingAndReportsConflict(t *testing.T) {
	cfg := testConfig()
	existing := map[string]string{
		"environment": "prod", // account 111 maps to dev -> conflict, preserved
		"createdby":   "arn:aws:iam::111111111111:user/someone-else",
		"Name":        "keep-me",
	}
	toApply, conflicts, err := PlanTags(cfg, existing, "111111111111", "arn:aws:iam::111111111111:user/alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 2 {
		t.Fatalf("want 2 conflicts, got %+v", conflicts)
	}
	if _, ok := toApply["environment"]; ok {
		t.Fatalf("conflicting environment must not be applied: %v", toApply)
	}
	if _, ok := toApply["createdby"]; ok {
		t.Fatalf("conflicting createdby must not be applied: %v", toApply)
	}
	if toApply["managedby"] != "tag-compliance" {
		t.Fatalf("managedby should be added: %v", toApply)
	}
}

func TestPlanTagsAddsAllWhenMissingAndUnknownAccountErrors(t *testing.T) {
	cfg := testConfig()
	toApply, conflicts, err := PlanTags(cfg, map[string]string{}, "222222222222", "arn:aws:iam::222222222222:user/ops")
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 0 || toApply["environment"] != "qa" || toApply["managedby"] != "tag-compliance" || toApply["createdby"] == "" {
		t.Fatalf("toApply=%v conflicts=%v", toApply, conflicts)
	}
	if _, _, err := PlanTags(cfg, map[string]string{}, "444444444444", "x"); err == nil {
		t.Fatal("expected error for unmapped account")
	}
}

func TestEnvironmentMappingValidation(t *testing.T) {
	cfg := testConfig()
	if cfg.AccountEnvironments["111111111111"] != "dev" {
		t.Fatal("mapping broken")
	}
	bad := cfg
	bad.AccountEnvironments = map[string]string{"111111111111": "staging"}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected validation error for staging")
	}
}

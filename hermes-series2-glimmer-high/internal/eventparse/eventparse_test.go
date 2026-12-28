package eventparse

import (
	"os"
	"testing"
)

func mustReadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseRunInstancesMultiple(t *testing.T) {
	parsed, err := Parse(mustReadFixture(t, "runinstances-multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if parsed.Account != "111111111111" || parsed.Region != "us-east-1" {
		t.Errorf("account/region = %s/%s", parsed.Account, parsed.Region)
	}
	if len(parsed.Resources) != 2 {
		t.Fatalf("want 2 resources, got %d: %+v", len(parsed.Resources), parsed.Resources)
	}
	if parsed.Resources[0].ID != "i-0aaa1111" || parsed.Resources[0].Kind != KindInstance {
		t.Errorf("first resource = %+v", parsed.Resources[0])
	}
	if parsed.CreatedBy != "deploy-role" {
		t.Errorf("CreatedBy = %q, want deploy-role (assumed-role name, not session)", parsed.CreatedBy)
	}
	if parsed.SkipAutoScaling {
		t.Error("ordinary RunInstances must not be flagged as Auto Scaling")
	}
}

func TestParseCreateVolumeIAMUser(t *testing.T) {
	parsed, err := Parse(mustReadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(parsed.Resources) != 1 || parsed.Resources[0].ID != "vol-0c1d2e3f" ||
		parsed.Resources[0].Kind != KindVolume || parsed.Region != "us-west-2" {
		t.Fatalf("unexpected parse: %+v", parsed)
	}
	if parsed.CreatedBy != "alice" {
		t.Errorf("CreatedBy = %q, want alice", parsed.CreatedBy)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	parsed, err := Parse(mustReadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(parsed.Resources) != 1 || parsed.Resources[0].ID != "orders-db" ||
		parsed.Resources[0].Kind != KindDBInstance || parsed.Account != "333333333333" {
		t.Fatalf("unexpected parse: %+v", parsed)
	}
	if parsed.CreatedBy != "db-deploy-role" {
		t.Errorf("CreatedBy = %q, want db-deploy-role", parsed.CreatedBy)
	}
}

func TestParseAutoScalingSkipped(t *testing.T) {
	parsed, err := Parse(mustReadFixture(t, "autoscaling-runinstances.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !parsed.SkipAutoScaling {
		t.Error("ASG-launched RunInstances must set SkipAutoScaling")
	}
}

func TestParseMalformedAndUnsupported(t *testing.T) {
	if _, err := Parse([]byte("{not json")); err == nil {
		t.Error("malformed JSON must error")
	}
	if _, err := Parse([]byte(`{"version":"0","detail":{}}`)); err == nil {
		t.Error("missing detail fields must error")
	}
	// Unsupported event name: a DescribeInstances event, not a create.
	body := `{"version":"0","id":"x","account":"111111111111","region":"us-east-1",
	"detail":{"eventName":"DescribeInstances","awsRegion":"us-east-1",
	"userIdentity":{"type":"IAMUser","userName":"alice"}}}`
	if _, err := Parse([]byte(body)); err == nil {
		t.Error("unsupported eventName must error")
	}
}

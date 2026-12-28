package events

import (
	"os"
	"path/filepath"
	"testing"
)

func mustParse(t *testing.T, body string) *ParsedEvent {
	t.Helper()
	ev, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return ev
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseEC2MultiInstance(t *testing.T) {
	ev := mustParse(t, fixture(t, "ec2_run_instances_multi.json"))
	if ev.SourceAccount != "111122223333" || ev.Region != "us-east-1" {
		t.Fatalf("account/region = %s/%s", ev.SourceAccount, ev.Region)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("want 2 resources, got %v", ev.Resources)
	}
	if ev.Resources[0].Kind != KindEC2Instance || ev.Resources[0].ID != "i-0aaa111" {
		t.Fatalf("resource 0 = %+v", ev.Resources[0])
	}
	if ev.Caller != "arn:aws:iam::111122223333:user/deploy-bot" {
		t.Fatalf("caller = %q", ev.Caller)
	}
	if ev.FromAutoScaling {
		t.Fatal("FromAutoScaling should be false")
	}
}

func TestParseEBSAssumedRoleCaller(t *testing.T) {
	ev := mustParse(t, fixture(t, "ebs_create_volume.json"))
	if len(ev.Resources) != 1 || ev.Resources[0].Kind != KindEBSVolume || ev.Resources[0].ID != "vol-0abc123" {
		t.Fatalf("resources = %+v", ev.Resources)
	}
	// Assumed role: createdby must be the STS ARN (role + session), not principalId.
	want := "arn:aws:sts::111122223333:assumed-role/CIRole/ci-session-42"
	if ev.Caller != want {
		t.Fatalf("caller = %q, want %q", ev.Caller, want)
	}
}

func TestParseRDS(t *testing.T) {
	ev := mustParse(t, fixture(t, "rds_create_db_instance.json"))
	if len(ev.Resources) != 1 || ev.Resources[0].Kind != KindRDSInstance || ev.Resources[0].ID != "orders-db" {
		t.Fatalf("resources = %+v", ev.Resources)
	}
	if ev.Region != "eu-west-1" || ev.SourceAccount != "222233334444" {
		t.Fatalf("region/account = %s/%s", ev.Region, ev.SourceAccount)
	}
}

func TestParseAutoScalingCaller(t *testing.T) {
	ev := mustParse(t, fixture(t, "ec2_autoscaling.json"))
	if !ev.FromAutoScaling {
		t.Fatal("expected FromAutoScaling=true")
	}
}

func TestParseMalformed(t *testing.T) {
	for _, body := range []string{
		"not json",
		`{"version":"0"}`,
		`{"detail":{"eventName":"RunInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::1:user/x","accountId":"111122223333"},"requestParameters":{},"responseElements":{}}}`,
		`{"detail":{"eventName":"TerminateInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::1:user/x","accountId":"111122223333"}}}`,
	} {
		if _, err := Parse(body); err == nil || !IsMalformed(err) {
			t.Fatalf("body %q: err = %v, want malformed", body, err)
		}
	}
}

func TestAllFixturesParse(t *testing.T) {
	for _, name := range []string{
		"ec2_run_instances_multi.json", "ebs_create_volume.json",
		"rds_create_db_instance.json", "ec2_autoscaling.json",
	} {
		mustParse(t, fixture(t, name))
	}
}

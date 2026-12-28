package events

import (
	"os"
	"strings"
	"testing"
)

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseEC2MultiInstance(t *testing.T) {
	pe, err := Parse(loadFixture(t, "ec2_run_instances_multi.json"))
	if err != nil {
		t.Fatal(err)
	}
	if pe.AccountID != "111111111111" || pe.Region != "us-east-1" {
		t.Fatalf("account/region = %s/%s", pe.AccountID, pe.Region)
	}
	if len(pe.Targets) != 3 {
		t.Fatalf("targets = %d, want 3", len(pe.Targets))
	}
	if pe.CallerIdentity != "alice" {
		t.Fatalf("caller = %q, want alice", pe.CallerIdentity)
	}
	if pe.AutoScaling {
		t.Fatal("ASG flag set for IAMUser event")
	}
}

func TestParseAssumedRoleCaller(t *testing.T) {
	pe, err := Parse(loadFixture(t, "ebs_create_volume.json"))
	if err != nil {
		t.Fatal(err)
	}
	if pe.CallerIdentity != "assumed-role/DeployRole/ci-session-42" {
		t.Fatalf("caller = %q", pe.CallerIdentity)
	}
	if len(pe.Targets) != 1 || pe.Targets[0].ID != "vol-0bbb111" || pe.Targets[0].Type != ResourceEBSVolume {
		t.Fatalf("targets = %+v", pe.Targets)
	}
}

func TestParseRDS(t *testing.T) {
	pe, err := Parse(loadFixture(t, "rds_create_db_instance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pe.Targets) != 1 || pe.Targets[0].ID != "orders-db" || pe.Targets[0].Type != ResourceRDSInstance {
		t.Fatalf("targets = %+v", pe.Targets)
	}
	if pe.CallerIdentity != "bob" {
		t.Fatalf("caller = %q", pe.CallerIdentity)
	}
}

func TestParseAutoScalingSkippedFlag(t *testing.T) {
	pe, err := Parse(loadFixture(t, "autoscaling_run_instances.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !pe.AutoScaling {
		t.Fatal("AutoScaling not detected")
	}
}

func TestParseMalformed(t *testing.T) {
	for _, body := range []string{"", "not json", `{"foo":1}`, `{"detail":{"eventName":"RunInstances"}}`} {
		if _, err := Parse(body); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("body %q: err = %v, want malformed", body, err)
		}
	}
}

func TestDeriveCallerIdentityRootAndService(t *testing.T) {
	if got := DeriveCallerIdentity(map[string]any{"type": "Root"}); got != "root" {
		t.Fatalf("root caller = %q", got)
	}
	if got := DeriveCallerIdentity(map[string]any{"type": "AWSService", "serviceName": "ec2"}); got != "service:ec2" {
		t.Fatalf("service caller = %q", got)
	}
	if got := DeriveCallerIdentity(map[string]any{}); got != "" {
		t.Fatalf("empty caller = %q", got)
	}
}

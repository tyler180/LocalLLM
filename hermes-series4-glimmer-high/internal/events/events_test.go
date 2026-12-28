package events_test

import (
	"os"
	"path/filepath"
	"testing"

	"tagcompliance/internal/events"
)

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseEC2MultiInstance(t *testing.T) {
	pe, err := events.Parse(loadFixture(t, "ec2_run_instances_multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if pe.SourceAccount != "222222222222" || pe.Region != "us-east-1" {
		t.Errorf("source/region = %s/%s", pe.SourceAccount, pe.Region)
	}
	if len(pe.ResourceIDs) != 2 || pe.ResourceIDs[0] != "i-0aaaaaaa111111111" || pe.ResourceIDs[1] != "i-0bbbbbbb222222222" {
		t.Errorf("ResourceIDs = %v", pe.ResourceIDs)
	}
	// Assumed role: createdby is the role name, not the session name.
	if pe.Caller != "DeployRole" {
		t.Errorf("Caller = %q, want DeployRole", pe.Caller)
	}
	if events.KindOf(pe.EventSource, pe.EventName) != events.KindEC2Instance {
		t.Errorf("kind = %v", events.KindOf(pe.EventSource, pe.EventName))
	}
	if pe.Failed {
		t.Error("Failed should be false")
	}
}

func TestParseEBSAndRDS(t *testing.T) {
	pe, err := events.Parse(loadFixture(t, "ebs_create_volume.json"))
	if err != nil {
		t.Fatalf("ebs Parse: %v", err)
	}
	if len(pe.ResourceIDs) != 1 || pe.ResourceIDs[0] != "vol-0123456789abcdef0" {
		t.Errorf("ebs ResourceIDs = %v", pe.ResourceIDs)
	}
	if pe.Caller != "alice" { // IAMUser -> userName
		t.Errorf("ebs Caller = %q", pe.Caller)
	}

	pe, err = events.Parse(loadFixture(t, "rds_create_db_instance.json"))
	if err != nil {
		t.Fatalf("rds Parse: %v", err)
	}
	if len(pe.ResourceIDs) != 1 || pe.ResourceIDs[0] != "mydb-prod" {
		t.Errorf("rds ResourceIDs = %v", pe.ResourceIDs)
	}
	if pe.Caller != "DbAdminRole" {
		t.Errorf("rds Caller = %q", pe.Caller)
	}
	if pe.SourceAccount != "333333333333" || pe.Region != "eu-west-1" {
		t.Errorf("rds source/region = %s/%s", pe.SourceAccount, pe.Region)
	}
}

func TestParseFailedAPIAndUnsupported(t *testing.T) {
	pe, err := events.Parse(loadFixture(t, "ec2_failed_api.json"))
	if err != nil {
		t.Fatalf("Parse failed-api: %v", err)
	}
	if !pe.Failed {
		t.Error("Failed should be true when errorCode present")
	}

	pe, err = events.Parse(loadFixture(t, "ec2_unsupported.json"))
	if err != nil {
		t.Fatalf("Parse unsupported: %v", err)
	}
	if events.KindOf(pe.EventSource, pe.EventName) != events.KindUnknown {
		t.Error("DescribeInstances should be KindUnknown")
	}
}

func TestParseMalformed(t *testing.T) {
	for _, body := range []string{
		"",
		"not json",
		`{"id":"x"}`,
		`{"id":"x","detail":{"eventSource":"ec2.amazonaws.com"}}`, // missing eventName/account/region
	} {
		if _, err := events.Parse(body); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", body)
		}
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "malformed.txt"))
	if err != nil {
		t.Fatalf("read malformed fixture: %v", err)
	}
	if _, err := events.Parse(string(raw)); err == nil {
		t.Error("malformed fixture parsed without error")
	}
}

func TestDeriveCreatedBy(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want string
	}{
		{"iam user", map[string]any{"type": "IAMUser", "userName": "alice", "arn": "arn:aws:iam::111111111111:user/alice"}, "alice"},
		{"assumed role", map[string]any{"type": "AssumedRole", "arn": "arn:aws:sts::222222222222:assumed-role/DeployRole/session-1", "principalId": "222222222222:DeployRole"}, "DeployRole"},
		{"assumed role no arn", map[string]any{"type": "AssumedRole", "principalId": "222222222222:DeployRole"}, "DeployRole"},
		{"service fallback to arn", map[string]any{"type": "AWSService", "arn": "arn:aws:sts::111111111111:assumed-role/x/y"}, "arn:aws:sts::111111111111:assumed-role/x/y"},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		if got := events.DeriveCreatedBy(c.in); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

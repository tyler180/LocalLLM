package events

import (
	"os"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseEC2MultipleInstances(t *testing.T) {
	p, err := Parse(loadFixture(t, "ec2_run_instances.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Account != "111122223333" || p.Region != "us-east-1" {
		t.Fatalf("account/region = %s/%s", p.Account, p.Region)
	}
	if p.Service != ServiceEC2 || p.EventName != "RunInstances" {
		t.Fatalf("service/event = %s/%s", p.Service, p.EventName)
	}
	if len(p.ResourceIDs) != 2 || p.ResourceIDs[0] != "i-0aaaa111" || p.ResourceIDs[1] != "i-0bbbb222" {
		t.Fatalf("ResourceIDs = %v", p.ResourceIDs)
	}
	if p.CreatedBy != "alice" {
		t.Fatalf("CreatedBy = %q, want alice", p.CreatedBy)
	}
}

func TestParseAssumedRoleCreatedByUsesSessionName(t *testing.T) {
	p, err := Parse(loadFixture(t, "ec2_run_instances_assumed_role.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.CreatedBy != "deploy-session-42" {
		t.Fatalf("CreatedBy = %q, want deploy-session-42", p.CreatedBy)
	}
	if p.Account != "444455556666" || p.Region != "eu-west-1" {
		t.Fatalf("account/region = %s/%s", p.Account, p.Region)
	}
}

func TestParseEBSAndRDS(t *testing.T) {
	p, err := Parse(loadFixture(t, "ebs_create_volume.json"))
	if err != nil {
		t.Fatalf("Parse ebs: %v", err)
	}
	if p.Service != ServiceEBS || len(p.ResourceIDs) != 1 || p.ResourceIDs[0] != "vol-0123456789abcdef0" {
		t.Fatalf("ebs parse: %+v", p)
	}
	if p.CreatedBy != "bob" {
		t.Fatalf("ebs CreatedBy = %q", p.CreatedBy)
	}

	p, err = Parse(loadFixture(t, "rds_create_db_instance.json"))
	if err != nil {
		t.Fatalf("Parse rds: %v", err)
	}
	if p.Service != ServiceRDS || len(p.ResourceIDs) != 1 || p.ResourceIDs[0] != "app-db" {
		t.Fatalf("rds parse: %+v", p)
	}
	if p.CreatedBy != "db-session-7" {
		t.Fatalf("rds CreatedBy = %q, want db-session-7", p.CreatedBy)
	}
}

func TestParseMalformedAndUnsupported(t *testing.T) {
	if _, err := Parse(loadFixture(t, "malformed.json")); err == nil {
		t.Fatal("expected error for malformed fixture")
	}
	p, err := Parse(loadFixture(t, "unsupported_start_instances.json"))
	if err != nil {
		t.Fatalf("unsupported should parse, got %v", err)
	}
	if p.Supported() {
		t.Fatal("StartInstances must be unsupported")
	}
}

func TestDeriveCreatedByFallbacks(t *testing.T) {
	// Assumed role without sessionContext: fall back to ARN session.
	got := DeriveCreatedBy([]byte(`{"type":"AssumedRole","arn":"arn:aws:sts::123456789012:assumed-role/DeployRole/my-session"}`))
	if got != "my-session" {
		t.Fatalf("got %q", got)
	}
	// Root.
	if got := DeriveCreatedBy([]byte(`{"type":"Root","arn":"arn:aws:sts::123456789012:root"}`)); got != "root" {
		t.Fatalf("root got %q", got)
	}
	// AWSService.
	if got := DeriveCreatedBy([]byte(`{"type":"AWSService","serviceName":"autoscaling.amazonaws.com"}`)); got != "autoscaling.amazonaws.com" {
		t.Fatalf("service got %q", got)
	}
	// Empty identity.
	if got := DeriveCreatedBy(nil); got != "" {
		t.Fatalf("empty got %q", got)
	}
}

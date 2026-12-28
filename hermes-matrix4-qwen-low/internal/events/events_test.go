package events

import (
	"os"
	"path/filepath"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMulti(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances_multi.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if evt.EventName != "RunInstances" {
		t.Errorf("eventName = %q", evt.EventName)
	}
	if len(evt.Resources) != 2 {
		t.Fatalf("want 2 resources, got %d", len(evt.Resources))
	}
	ids := []string{evt.Resources[0].ID, evt.Resources[1].ID}
	if ids[0] != "i-0aaa1111bbbb2222" || ids[1] != "i-0ccc3333dddd4444" {
		t.Errorf("unexpected resource ids: %v", ids)
	}
	if evt.AccountID != "111111111111" {
		t.Errorf("accountID = %q", evt.AccountID)
	}
	if evt.AWSRegion != "us-east-1" {
		t.Errorf("region = %q", evt.AWSRegion)
	}
	if !evt.Caller.ViaRole {
		t.Error("expected caller via assumed role")
	}
	want := "arn:aws:sts::111111111111:assumed-role/PlatformDeployRole/deploy-session"
	if evt.Caller.DisplayName() != want {
		t.Errorf("createdby = %q, want %q", evt.Caller.DisplayName(), want)
	}
	if evt.Caller.SessionIssuer != "arn:aws:iam::111111111111:role/PlatformDeployRole" {
		t.Errorf("sessionIssuer = %q", evt.Caller.SessionIssuer)
	}
	tags := evt.ExistingTags()
	if tags["managedby"] != "platform-team" {
		t.Errorf("managedby = %q", tags["managedby"])
	}
	if tags["Name"] != "web-node" {
		t.Errorf("Name = %q", tags["Name"])
	}
}

func TestParseASGManaged(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances_asg.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !evt.IsASGManaged() {
		t.Fatal("expected ASG-managed detection")
	}
}

func TestParseCreateVolume(t *testing.T) {
	evt, err := Parse(loadFixture(t, "createvolume_notags.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(evt.Resources) != 1 || evt.Resources[0].ID != "vol-0abc1234def567890" {
		t.Fatalf("resources = %+v", evt.Resources)
	}
	if evt.EventName != "CreateVolume" || evt.AWSRegion != "eu-west-1" {
		t.Errorf("event/region mismatch: %s %s", evt.EventName, evt.AWSRegion)
	}
	if evt.Caller.ViaRole {
		t.Error("IAMUser should not be ViaRole")
	}
	if got := evt.Caller.DisplayName(); got != "arn:aws:iam::222222222222:user/data-eng/bhargav" {
		t.Errorf("createdby = %q", got)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	evt, err := Parse(loadFixture(t, "createdbinstance_conflict.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(evt.Resources) != 1 || evt.Resources[0].ID != "orders-prod-db" {
		t.Fatalf("resources = %+v", evt.Resources)
	}
	if EventType(evt.EventName).Service() != "rds" {
		t.Error("expected rds service")
	}
	tags := evt.ExistingTags()
	if tags["environment"] != "staging" || tags["managedby"] != "dba-team" {
		t.Errorf("tags = %v", tags)
	}
}

func TestParseCompliantFixture(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances_compliant.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if evt.IsASGManaged() {
		t.Error("compliant fixture must not look ASG-managed")
	}
	if len(evt.Resources) != 1 {
		t.Fatalf("resources = %+v", evt.Resources)
	}
}

func TestParseFailedCall(t *testing.T) {
	evt, err := Parse(loadFixture(t, "failed_call.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if evt.ErrorCode == "" {
		t.Error("expected errorCode")
	}
	if len(evt.Resources) != 0 {
		t.Errorf("failed call should yield no resources: %+v", evt.Resources)
	}
}

func TestParseMalformed(t *testing.T) {
	if _, err := Parse(loadFixture(t, "malformed.json")); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	if _, err := Parse([]byte(`{"source":"aws.ec2","detail":{}}`)); err == nil {
		t.Fatal("expected error for missing eventName")
	}
}

func TestParseUnmappedAccount(t *testing.T) {
	evt, err := Parse(loadFixture(t, "unmapped_account.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if evt.AccountID != "999999999999" {
		t.Errorf("accountID = %q", evt.AccountID)
	}
}

func TestParseBareCloudTrailRecord(t *testing.T) {
	body := []byte(`{
		"eventName": "CreateVolume",
		"eventSource": "ec2.amazonaws.com",
		"awsRegion": "us-east-2",
		"userIdentity": {"type": "IAMUser", "arn": "arn:aws:iam::123456789012:user/x", "accountId": "123456789012"},
		"responseElements": {"volumeId": "vol-bare123"}
	}`)
	evt, err := Parse(body)
	if err != nil {
		t.Fatalf("parse bare record: %v", err)
	}
	if len(evt.Resources) != 1 || evt.Resources[0].ID != "vol-bare123" {
		t.Errorf("resources = %+v", evt.Resources)
	}
}

func TestParseMissingVolumeID(t *testing.T) {
	body := []byte(`{"detail":{"eventName":"CreateVolume","responseElements":{}}}`)
	if _, err := Parse(body); err == nil {
		t.Fatal("expected error when volumeId missing")
	}
}

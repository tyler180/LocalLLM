package pipeline_test

import (
	"testing"

	"tag-compliance/internal/pipeline"
)

func TestParseRunInstancesEnvelopeFixture(t *testing.T) {
	body := readFixture(t, "runinstances-multiple.json")
	ev, err := pipeline.ParseCloudTrailEvent([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev.EventName != "RunInstances" {
		t.Errorf("eventName = %q", ev.EventName)
	}
	if ev.UserIdentity.AccountID != "111111111111" {
		t.Errorf("account = %q", ev.UserIdentity.AccountID)
	}
	if ev.AWSRegion != "us-east-1" {
		t.Errorf("region = %q", ev.AWSRegion)
	}
	if ev.UserIdentity.Type != "AssumedRole" {
		t.Errorf("identity type = %q", ev.UserIdentity.Type)
	}

	cls, err := pipeline.Classify(ev)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if cls.Kind != pipeline.KindEC2Instance {
		t.Errorf("kind = %q", cls.Kind)
	}
	want := []string{"i-0aaa1111111111111", "i-0bbb2222222222222", "i-0ccc3333333333333"}
	if len(cls.IDs) != len(want) {
		t.Fatalf("ids = %v, want %v", cls.IDs, want)
	}
	for i := range want {
		if cls.IDs[i] != want[i] {
			t.Errorf("ids[%d] = %q, want %q", i, cls.IDs[i], want[i])
		}
	}
}

func TestParseDirectCloudTrailVolumeFixture(t *testing.T) {
	body := readFixture(t, "createvolume.json")
	ev, err := pipeline.ParseCloudTrailEvent([]byte(body))
	if err != nil {
		t.Fatalf("parse bare CloudTrail event: %v", err)
	}
	cls, err := pipeline.Classify(ev)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if cls.Kind != pipeline.KindEBSVolume || len(cls.IDs) != 1 || cls.IDs[0] != "vol-0abc123def456789" {
		t.Errorf("unexpected classification: %+v", cls)
	}
}

func TestParseCreateDBInstanceFixture(t *testing.T) {
	body := readFixture(t, "createdbinstance.json")
	ev, err := pipeline.ParseCloudTrailEvent([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cls, err := pipeline.Classify(ev)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if cls.Kind != pipeline.KindRDSInstance || len(cls.IDs) != 1 || cls.IDs[0] != "orders-prod-1" {
		t.Errorf("unexpected classification: %+v", cls)
	}
}

func TestParseMalformedFixture(t *testing.T) {
	body := readFixture(t, "malformed.json")
	if _, err := pipeline.ParseCloudTrailEvent([]byte(body)); err == nil {
		t.Fatal("expected parse error for malformed fixture")
	}
}

func TestClassifyUnsupportedEvent(t *testing.T) {
	body := readFixture(t, "unsupported.json")
	ev, err := pipeline.ParseCloudTrailEvent([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cls, err := pipeline.Classify(ev)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if !cls.Skip || cls.Reason != "unsupported-event:TerminateInstances" {
		t.Errorf("expected skip, got %+v", cls)
	}
}

func TestClassifyAPIErrorEvent(t *testing.T) {
	body := readFixture(t, "apierror.json")
	ev, err := pipeline.ParseCloudTrailEvent([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cls, err := pipeline.Classify(ev)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if !cls.Skip || cls.Reason != "api-error:AccessDenied" {
		t.Errorf("expected skip, got %+v", cls)
	}
}

func TestClassifyMissingResponseElements(t *testing.T) {
	cases := []string{
		`{"eventName":"RunInstances","responseElements":{}}`,
		`{"eventName":"RunInstances","responseElements":{"instancesSet":{"items":[]}}}`,
		`{"eventName":"CreateVolume","responseElements":{}}`,
		`{"eventName":"CreateDBInstance","responseElements":{}}`,
	}
	for _, body := range cases {
		ev, err := pipeline.ParseCloudTrailEvent([]byte(body))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if _, err := pipeline.Classify(ev); err == nil {
			t.Errorf("expected error for %s", body)
		}
	}
}

func TestParseMissingEventName(t *testing.T) {
	if _, err := pipeline.ParseCloudTrailEvent([]byte(`{"version":"0","detail":{"awsRegion":"us-east-1"}}`)); err == nil {
		t.Fatal("expected error when eventName is missing")
	}
}

func TestMergeTagsDeterministic(t *testing.T) {
	desired := map[string]string{
		"createdby":   "iam-user/alice",
		"environment": "dev",
		"managedby":   "platform-team",
	}
	existing := []pipeline.Tag{
		{Key: "environment", Value: "dev"}, // compliant
		{Key: "managedby", Value: "other"}, // conflict
	}
	add, conflicts := pipeline.MergeTags(desired, existing)
	if len(add) != 1 || add[0].Key != "createdby" {
		t.Errorf("add = %+v, want only createdby", add)
	}
	if len(conflicts) != 1 || conflicts[0].Key != "managedby" || conflicts[0].Existing != "other" || conflicts[0].Desired != "platform-team" {
		t.Errorf("conflicts = %+v", conflicts)
	}
}

func TestIsASGManaged(t *testing.T) {
	if !pipeline.IsASGManaged([]pipeline.Tag{{Key: pipeline.ASGTagKey, Value: "asg"}}) {
		t.Error("expected ASG-managed")
	}
	if pipeline.IsASGManaged([]pipeline.Tag{{Key: "Name", Value: "web"}}) {
		t.Error("expected not ASG-managed")
	}
}

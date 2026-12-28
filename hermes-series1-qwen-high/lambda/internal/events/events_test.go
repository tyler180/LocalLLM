package events

import (
	"os"
	"path/filepath"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

func TestParseRunInstancesFixture(t *testing.T) {
	evs, err := Parse(readFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(evs) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evs))
	}
	ev := evs[0]
	if ev.EventName != "RunInstances" {
		t.Errorf("eventName = %q", ev.EventName)
	}
	if ev.AWSRegion != "us-east-1" {
		t.Errorf("region = %q", ev.AWSRegion)
	}
	if ev.SourceAccount != "111111111111" {
		t.Errorf("sourceAccount = %q", ev.SourceAccount)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(ev.Resources))
	}
	ids := []string{ev.Resources[0].ID, ev.Resources[1].ID}
	if ids[0] != "i-0123456789abcdef0" || ids[1] != "i-0fedcba9876543210" {
		t.Errorf("resource ids = %v", ids)
	}
	if ev.AutoScaling {
		t.Error("non-ASG event flagged AutoScaling")
	}
	// createdby must derive from the assumed-role ARN.
	if ev.Caller.CreatedBy != "assumed-role/PlatformDeployRole/deploy-session" {
		t.Errorf("createdBy = %q", ev.Caller.CreatedBy)
	}
	if ev.Caller.PrincipalType != "AssumedRole" {
		t.Errorf("principalType = %q", ev.Caller.PrincipalType)
	}
	// Creation tags from tagSpecifications.
	found := map[string]string{}
	for _, tg := range ev.CreationTags {
		found[tg.Key] = tg.Value
	}
	if found["Name"] != "web-tier" || found["managedby"] != "terraform" {
		t.Errorf("creationTags = %v", ev.CreationTags)
	}
}

func TestParseCreateVolumeFixture(t *testing.T) {
	evs, err := Parse(readFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(evs) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evs))
	}
	ev := evs[0]
	if ev.EventName != "CreateVolume" {
		t.Errorf("eventName = %q", ev.EventName)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].ID != "vol-0abcdef1234567890" {
		t.Errorf("resources = %+v", ev.Resources)
	}
	if ev.SourceAccount != "222222222222" {
		t.Errorf("sourceAccount = %q", ev.SourceAccount)
	}
	if ev.Caller.CreatedBy != "arn:aws:iam::222222222222:user/alice" {
		t.Errorf("createdBy for IAMUser = %q", ev.Caller.CreatedBy)
	}
	if len(ev.CreationTags) != 1 || ev.CreationTags[0].Key != "managedby" {
		t.Errorf("creationTags = %+v", ev.CreationTags)
	}
}

func TestParseCreateDBInstanceFixture(t *testing.T) {
	evs, err := Parse(readFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ev := evs[0]
	if ev.EventName != "CreateDBInstance" {
		t.Errorf("eventName = %q", ev.EventName)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].ID != "orders-db-prod" {
		t.Errorf("resources = %+v", ev.Resources)
	}
	if ev.Caller.CreatedBy != "assumed-role/DbProvisionerRole/db-deploy" {
		t.Errorf("createdBy = %q", ev.Caller.CreatedBy)
	}
	if len(ev.CreationTags) != 1 || ev.CreationTags[0].Key != "managedby" || ev.CreationTags[0].Value != "terraform" {
		t.Errorf("creationTags = %+v", ev.CreationTags)
	}
}

func TestParseAutoScalingSkipped(t *testing.T) {
	evs, err := Parse(readFixture(t, "autoscaling-runinstances.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !evs[0].AutoScaling {
		t.Error("ASG-launched instance not detected as AutoScaling")
	}
}

func TestParseBareCloudTrailRecord(t *testing.T) {
	body := `{"eventName":"CreateVolume","awsRegion":"us-east-2","eventTime":"2026-01-01T00:00:00Z","eventID":"evt-1","readOnly":false,"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::444444444444:user/bob","accountId":"444444444444"},"responseElements":{"volumeId":"vol-bare1"},"recipientAccountId":"444444444444"}`
	evs, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(evs) != 1 || evs[0].Resources[0].ID != "vol-bare1" {
		t.Fatalf("unexpected: %+v", evs)
	}
	if evs[0].SourceAccount != "444444444444" {
		t.Errorf("sourceAccount = %q", evs[0].SourceAccount)
	}
}

func TestParseRecordsWrapper(t *testing.T) {
	body := `{"Records":[{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-2","readOnly":false,"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::555555555555:user/carol","accountId":"555555555555"},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-multi1"},{"instanceId":"i-multi2"}]}},"recipientAccountId":"555555555555"}]}`
	evs, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(evs) != 1 || len(evs[0].Resources) != 2 {
		t.Fatalf("unexpected: %+v", evs)
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string]string{
		"not json":          `}{ broken`,
		"empty":             ``,
		"unknown shape":     `{"foo":"bar"}`,
		"failed API call":   `{"eventName":"RunInstances","errorCode":"AccessDenied","readOnly":false,"responseElements":{}}`,
		"readOnly call":     `{"eventName":"DescribeInstances","readOnly":true}`,
		"unsupported event": `{"eventName":"TerminateInstances","readOnly":false,"responseElements":{}}`,
		"no resources":      `{"eventName":"CreateVolume","readOnly":false,"responseElements":{}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(body); err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}

func TestParseAssumedRoleWithoutSession(t *testing.T) {
	body := `{"eventName":"CreateVolume","awsRegion":"us-east-1","eventID":"evt-3","readOnly":false,"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::666666666666:assumed-role/BareRole","accountId":"666666666666"},"responseElements":{"volumeId":"vol-x"},"recipientAccountId":"666666666666"}`
	evs, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if evs[0].Caller.CreatedBy != "assumed-role/BareRole" {
		t.Errorf("createdBy = %q", evs[0].Caller.CreatedBy)
	}
}

func TestParseServicePrincipalInvokedBy(t *testing.T) {
	body := `{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-4","readOnly":false,"userIdentity":{"type":"Service","principalId":"autoscaling.amazonaws.com","invokedBy":"autoscaling.amazonaws.com","accountId":"111111111111"},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-asg-svc"}]}},"recipientAccountId":"111111111111"}`
	evs, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !evs[0].AutoScaling {
		t.Error("service principal autoscaling.amazonaws.com not detected")
	}
	if evs[0].Caller.CreatedBy != "autoscaling.amazonaws.com" {
		t.Errorf("createdBy = %q", evs[0].Caller.CreatedBy)
	}
}

package events

import (
	"os"
	"path/filepath"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", name))
	if err != nil {
		t.Fatalf("load fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesSingle(t *testing.T) {
	ev, err := Parse(loadFixture(t, "runinstances_single.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != "RunInstances" {
		t.Errorf("EventName = %q", ev.EventName)
	}
	if ev.AccountID != "111111111111" {
		t.Errorf("AccountID = %q", ev.AccountID)
	}
	if ev.Region != "us-east-1" {
		t.Errorf("Region = %q", ev.Region)
	}
	if len(ev.ResourceIDs) != 1 || ev.ResourceIDs[0] != "i-0abcdef1234567890" {
		t.Errorf("ResourceIDs = %v", ev.ResourceIDs)
	}
	if ev.AutoScaling {
		t.Error("AutoScaling = true, want false")
	}
	// createdby must derive from the assumed role's session issuer.
	want := "arn:aws:iam::111111111111:role/DeployRole"
	if ev.CreatedBy != want {
		t.Errorf("CreatedBy = %q, want %q", ev.CreatedBy, want)
	}
	if ev.CallerType != "AssumedRole" {
		t.Errorf("CallerType = %q", ev.CallerType)
	}
}

func TestParseRunInstancesMulti(t *testing.T) {
	ev, err := Parse(loadFixture(t, "runinstances_multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(ev.ResourceIDs) != 3 {
		t.Fatalf("ResourceIDs = %v, want 3 ids", ev.ResourceIDs)
	}
	want := map[string]bool{
		"i-0aaa1111111111111": true,
		"i-0bbb2222222222222": true,
		"i-0ccc3333333333333": true,
	}
	for _, id := range ev.ResourceIDs {
		if !want[id] {
			t.Errorf("unexpected resource id %q", id)
		}
	}
	if ev.AccountID != "222222222222" || ev.Region != "eu-west-1" {
		t.Errorf("account/region = %s/%s", ev.AccountID, ev.Region)
	}
	// IAMUser caller: createdby is the user ARN directly.
	if ev.CreatedBy != "arn:aws:iam::222222222222:user/deployer" {
		t.Errorf("CreatedBy = %q", ev.CreatedBy)
	}
}

func TestParseAutoScalingSkipped(t *testing.T) {
	ev, err := Parse(loadFixture(t, "runinstances_autoscaling.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !ev.AutoScaling {
		t.Fatal("AutoScaling = false, want true (aws:autoscaling:groupName tag present)")
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != "CreateVolume" {
		t.Errorf("EventName = %q", ev.EventName)
	}
	if len(ev.ResourceIDs) != 1 || ev.ResourceIDs[0] != "vol-0deadbeefcafe1234" {
		t.Errorf("ResourceIDs = %v", ev.ResourceIDs)
	}
	if ev.Region != "ap-southeast-2" {
		t.Errorf("Region = %q", ev.Region)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(loadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != "CreateDBInstance" {
		t.Errorf("EventName = %q", ev.EventName)
	}
	if len(ev.ResourceIDs) != 1 || ev.ResourceIDs[0] != "orders-db-prod" {
		t.Errorf("ResourceIDs = %v", ev.ResourceIDs)
	}
	if ev.EventSource != "rds.amazonaws.com" {
		t.Errorf("EventSource = %q", ev.EventSource)
	}
}

func TestParseAPIErrorIsSkippedNotFailed(t *testing.T) {
	ev, err := Parse(loadFixture(t, "api_error.json"))
	if err != nil {
		t.Fatalf("Parse should not fail API-error events: %v", err)
	}
	if ev.APIError != "Client.InvalidParameterNotFound" {
		t.Errorf("APIError = %q", ev.APIError)
	}
	if len(ev.ResourceIDs) != 0 {
		t.Errorf("ResourceIDs = %v, want none", ev.ResourceIDs)
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string]string{
		"not json":       `{{{`,
		"empty body":     ``,
		"missing detail": `{"id":"x","source":"aws.ec2"}`,
		"bad source":     `{"id":"x","source":"aws.s3","detail":{"eventName":"PutObject","eventSource":"s3.amazonaws.com","awsRegion":"us-east-1","userIdentity":{"accountId":"111111111111"},"responseElements":{}}}`,
		"bad event":      `{"id":"x","source":"aws.ec2","detail":{"eventName":"DescribeInstances","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1","userIdentity":{"accountId":"111111111111"},"responseElements":{}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(body)); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestParseMissingAccountAndRegion(t *testing.T) {
	body := `{"id":"x","source":"aws.ec2","detail":{"eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","userIdentity":{"type":"IAMUser","principalId":"AIDAX"},"responseElements":{"volumeId":"vol-1"}}}`
	if _, err := Parse([]byte(body)); err == nil {
		t.Fatal("expected error when account and region are unresolvable")
	}
}

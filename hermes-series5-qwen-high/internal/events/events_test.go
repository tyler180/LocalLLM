package events

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMultiple(t *testing.T) {
	got, err := Parse(readFixture(t, "runinstances_multiple.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 event, got %d", len(got))
	}
	ev := got[0]
	if ev.EventName != "RunInstances" || ev.EventSource != "ec2.amazonaws.com" {
		t.Errorf("wrong event identity: %s/%s", ev.EventSource, ev.EventName)
	}
	if ev.AccountID != "111111111111" {
		t.Errorf("account = %q", ev.AccountID)
	}
	if ev.AwsRegion != "us-east-1" {
		t.Errorf("region = %q", ev.AwsRegion)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("expected 2 instance resources, got %d", len(ev.Resources))
	}
	if ev.Resources[0].ID != "i-0aaa1111bbbb2222" || ev.Resources[1].ID != "i-0aaa1111bbbb3333" {
		t.Errorf("unexpected resource IDs: %+v", ev.Resources)
	}
	if ev.Resources[0].Type != ResourceInstance {
		t.Errorf("resource type = %q", ev.Resources[0].Type)
	}
	if ev.Resources[0].ARN != "arn:aws:ec2:us-east-1:111111111111:instance/i-0aaa1111bbbb2222" {
		t.Errorf("instance ARN = %q", ev.Resources[0].ARN)
	}
	// Caller resolution through an assumed role.
	if ev.CallerType != "AssumedRole" {
		t.Errorf("caller type = %q", ev.CallerType)
	}
	if ev.CallerARN != "arn:aws:sts::111111111111:assumed-role/TerraformLaunchSession/ec2-api" {
		t.Errorf("caller ARN = %q", ev.CallerARN)
	}
	if ev.RoleName != "TerraformLaunchSession" || ev.SessionName != "ec2-api" {
		t.Errorf("role/session = %q/%q", ev.RoleName, ev.SessionName)
	}
}

func TestParseCreateVolume(t *testing.T) {
	got, err := Parse(readFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(got) != 1 || len(got[0].Resources) != 1 {
		t.Fatalf("expected exactly one resource, got %+v", got)
	}
	res := got[0].Resources[0]
	if res.Type != ResourceVolume || res.ID != "vol-0deadbeefcafe1234" {
		t.Errorf("unexpected resource: %+v", res)
	}
	if got[0].AccountID != "222222222222" || got[0].AwsRegion != "eu-west-1" {
		t.Errorf("account/region = %s/%s", got[0].AccountID, got[0].AwsRegion)
	}
	if got[0].CallerType != "IAMUser" || got[0].CallerARN != "arn:aws:iam::222222222222:user/ci-deployer" {
		t.Errorf("caller = %s %s", got[0].CallerType, got[0].CallerARN)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	got, err := Parse(readFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(got) != 1 || len(got[0].Resources) != 1 {
		t.Fatalf("expected exactly one resource, got %+v", got)
	}
	res := got[0].Resources[0]
	if res.Type != ResourceDBInst || res.ID != "orders-prod-01" {
		t.Errorf("unexpected resource: %+v", res)
	}
	wantARN := "arn:aws:rds:us-west-2:333333333333:db:orders-prod-01"
	if res.ARN != wantARN {
		t.Errorf("ARN = %q, want %q", res.ARN, wantARN)
	}
	if got[0].RoleName != "OrgAccountAccessRole" {
		t.Errorf("role name = %q", got[0].RoleName)
	}
}

func TestParseMalformed(t *testing.T) {
	_, err := Parse(readFixture(t, "malformed.txt"))
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("expected ErrMalformed, got %v", err)
	}
}

func TestParseUnsupported(t *testing.T) {
	_, err := Parse(readFixture(t, "unsupported_describeinstances.json"))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}
}

func TestParseFailedCallIgnored(t *testing.T) {
	// A failed RunInstances (errorCode) creates no resources: parse must
	// return no events and no error.
	got, err := Parse(readFixture(t, "runinstances_failed.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no events, got %+v", got)
	}
}

func TestParseEmptyDetail(t *testing.T) {
	body := []byte(`{"id":"x","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2","account":"111111111111"}`)
	_, err := Parse(body)
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("expected ErrMalformed for missing detail, got %v", err)
	}
}

package events

import (
	"os"
	"path/filepath"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseRunInstancesMulti(t *testing.T) {
	ev, err := Parse(readFixture(t, "run-instances-multi.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev == nil {
		t.Fatal("expected event, got nil")
	}
	if ev.EventType != EventRunInstances {
		t.Errorf("EventType = %q", ev.EventType)
	}
	if len(ev.ResourceIDs) != 2 || ev.ResourceIDs[0] != "i-0aaa1111111111111" || ev.ResourceIDs[1] != "i-0bbb2222222222222" {
		t.Errorf("ResourceIDs = %v", ev.ResourceIDs)
	}
	if ev.AccountID != "111111111111" || ev.Region != "us-east-1" {
		t.Errorf("account/region = %s/%s", ev.AccountID, ev.Region)
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(readFixture(t, "create-volume.json"))
	if err != nil || ev == nil {
		t.Fatalf("parse: %v %v", ev, err)
	}
	if ev.EventType != EventCreateVolume || ev.ResourceIDs[0] != "vol-0ccc3333333333333" {
		t.Errorf("got %+v", ev)
	}
	if ev.CallerType != "IAMUser" {
		t.Errorf("CallerType = %q", ev.CallerType)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(readFixture(t, "create-db-instance.json"))
	if err != nil || ev == nil {
		t.Fatalf("parse: %v %v", ev, err)
	}
	if ev.EventType != EventCreateDBInstance || ev.ResourceIDs[0] != "orders-db-prod-01" {
		t.Errorf("got %+v", ev)
	}
}

func TestParseUnrelatedSourceSkipped(t *testing.T) {
	ev, err := Parse(readFixture(t, "unrelated-event.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev != nil {
		t.Errorf("expected nil for unrelated source, got %+v", ev)
	}
}

func TestParseMalformedDetail(t *testing.T) {
	_, err := Parse(readFixture(t, "malformed.json"))
	if err == nil {
		t.Fatal("expected error for malformed detail")
	}
}

func TestParseGarbageBody(t *testing.T) {
	_, err := Parse(`{not json`)
	if err == nil {
		t.Fatal("expected error for garbage body")
	}
}

func TestParseRunInstancesNoIDs(t *testing.T) {
	body := `{"id":"x","source":"aws.cloudtrail","detail":{"eventID":"e1","eventName":"RunInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::1:user/a","accountId":"1"},"responseElements":{"instancesSet":{"items":[]}}}}`
	_, err := Parse(body)
	if err == nil {
		t.Fatal("expected error when RunInstances has no instance ids")
	}
}

func TestDerivedCreatedFromAssumedRole(t *testing.T) {
	e := &Event{
		CallerArn:  "arn:aws:sts::111111111111:assumed-role/OrgRole/deploy-session",
		CallerType: "AssumeRole",
	}
	if got := DerivedCreatedFrom(e); got != "assumed-role/OrgRole/deploy-session" {
		t.Errorf("got %q", got)
	}
}

func TestDerivedCreatedFromIAMUser(t *testing.T) {
	e := &Event{
		CallerArn:  "arn:aws:iam::222222222222:user/ci-bot",
		CallerType: "IAMUser",
	}
	if got := DerivedCreatedFrom(e); got != "user/ci-bot" {
		t.Errorf("got %q", got)
	}
}

func TestDerivedCreatedFromUnknown(t *testing.T) {
	e := &Event{}
	if got := DerivedCreatedFrom(e); got != "unknown" {
		t.Errorf("got %q", got)
	}
}

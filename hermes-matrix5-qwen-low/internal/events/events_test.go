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

func TestParseRunInstances(t *testing.T) {
	p, err := Parse(loadFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.CloudTrail.EventName != "RunInstances" {
		t.Fatalf("eventName = %q", p.CloudTrail.EventName)
	}
	res, err := ExtractResources(p.CloudTrail)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(res))
	}
	if res[0].ID != "i-0aaa1111bbbb2222" || res[1].ID != "i-0ccc3333dddd4444" {
		t.Fatalf("unexpected ids: %+v", res)
	}
	if res[0].Kind != KindEC2Instance {
		t.Fatalf("kind = %q", res[0].Kind)
	}
}

func TestParseCreateVolume(t *testing.T) {
	p, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res, err := ExtractResources(p.CloudTrail)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(res) != 1 || res[0].ID != "vol-0abc1234def567890" || res[0].Kind != KindEBSVolume {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	p, err := Parse(loadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res, err := ExtractResources(p.CloudTrail)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(res) != 1 || res[0].ID != "orders-db-prod-01" || res[0].Kind != KindRDSDB {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestParseMalformed(t *testing.T) {
	if _, err := Parse([]byte("not json at all")); err == nil {
		t.Fatal("expected error for non-JSON body")
	}
	if _, err := Parse([]byte(`{"id":"x"}`)); err == nil {
		t.Fatal("expected error for missing detail")
	}
	// instancesSet present but wrong shape -> malformed extraction
	p, err := Parse(loadFixture(t, "malformed-instanceset.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := ExtractResources(p.CloudTrail); err == nil {
		t.Fatal("expected error for malformed instancesSet")
	}
}

func TestParseUnsupportedEvent(t *testing.T) {
	p, err := Parse(loadFixture(t, "unsupported-event.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err = ExtractResources(p.CloudTrail)
	if err == nil {
		t.Fatal("expected ErrUnsupportedEvent")
	}
}

func TestSourceAccountAndRegion(t *testing.T) {
	p, err := Parse(loadFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := SourceAccount(p.CloudTrail, p.Envelope); got != "111111111111" {
		t.Fatalf("account = %q", got)
	}
	if got := Region(p.Envelope, p.CloudTrail); got != "us-east-1" {
		t.Fatalf("region = %q", got)
	}
}

func TestSourceAccountFallback(t *testing.T) {
	// No recipientAccountId: fall back to caller ARN account.
	body := []byte(`{"id":"1","detail-type":"AWS API Call via CloudTrail","region":"us-east-1","detail":{"eventName":"CreateVolume","awsRegion":"us-east-1","userIdentity":{"arn":"arn:aws:iam::999988887777:user/x"},"responseElements":{"volumeId":"vol-1"}}}`)
	p, err := Parse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := SourceAccount(p.CloudTrail, p.Envelope); got != "999988887777" {
		t.Fatalf("account = %q", got)
	}
}

func TestCreatedByAssumedRole(t *testing.T) {
	p, err := Parse(loadFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := CreatedBy(p.CloudTrail)
	want := "assumed-role/TagEnforcerRole/deploy-session"
	if got != want {
		t.Fatalf("createdby = %q, want %q", got, want)
	}
}

func TestCreatedByIAMUser(t *testing.T) {
	p, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := CreatedBy(p.CloudTrail); got != "user/ci-bot" {
		t.Fatalf("createdby = %q", got)
	}
}

func TestRequestHasASGTag(t *testing.T) {
	asg, err := Parse(loadFixture(t, "runinstances-asg.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !RequestHasASGTag(asg.CloudTrail) {
		t.Fatal("expected ASG tag detection")
	}
	plain, err := Parse(loadFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if RequestHasASGTag(plain.CloudTrail) {
		t.Fatal("did not expect ASG tag")
	}
}

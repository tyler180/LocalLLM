package events

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/errs"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("loading fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMulti(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances_multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if evt == nil {
		t.Fatal("expected parsed event, got nil")
	}
	if len(evt.Resources) != 3 {
		t.Fatalf("expected 3 instances from multi RunInstances, got %d", len(evt.Resources))
	}
	ids := []string{evt.Resources[0].ID, evt.Resources[1].ID, evt.Resources[2].ID}
	want := []string{"i-0aaa1111bbbb2222", "i-0ccc3333dddd4444", "i-0eee5555ffff6666"}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("resource %d: got %s want %s", i, ids[i], want[i])
		}
		if evt.Resources[i].Kind != KindInstance {
			t.Errorf("resource %d kind = %s, want instance", i, evt.Resources[i].Kind)
		}
	}
	if evt.Account != "111111111111" || evt.Region != "us-east-1" {
		t.Errorf("account/region = %s/%s", evt.Account, evt.Region)
	}
	if evt.EventName != "RunInstances" {
		t.Errorf("eventName = %s", evt.EventName)
	}
	if evt.CreatedBy != "assumed-role/OrgAccessRole/deploy-session" {
		t.Errorf("createdBy = %q", evt.CreatedBy)
	}
	if evt.IsASGManaged() {
		t.Error("console launch should not be ASG-managed")
	}
}

func TestParseCreateVolume(t *testing.T) {
	evt, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil || evt == nil {
		t.Fatalf("Parse: evt=%v err=%v", evt, err)
	}
	if len(evt.Resources) != 1 || evt.Resources[0].ID != "vol-0abc1234def567890" || evt.Resources[0].Kind != KindVolume {
		t.Fatalf("unexpected resources: %+v", evt.Resources)
	}
	if evt.Account != "222222222222" || evt.Region != "eu-west-1" {
		t.Errorf("account/region = %s/%s", evt.Account, evt.Region)
	}
	if evt.CreatedBy != "iam-user/data-eng.example" {
		t.Errorf("createdBy = %q", evt.CreatedBy)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	evt, err := Parse(loadFixture(t, "createdbinstance.json"))
	if err != nil || evt == nil {
		t.Fatalf("Parse: evt=%v err=%v", evt, err)
	}
	if len(evt.Resources) != 1 {
		t.Fatalf("expected 1 resource, got %+v", evt.Resources)
	}
	r := evt.Resources[0]
	if r.Kind != KindDBInstance || r.ID != "orders-db-prod-1" {
		t.Fatalf("unexpected resource: %+v", r)
	}
	if r.ARN != "arn:aws:rds:us-west-2:333333333333:db:orders-db-prod-1" {
		t.Errorf("arn = %s", r.ARN)
	}
	if evt.CreatedBy != "assumed-role/CIExecutionRole/ci-role-session" {
		t.Errorf("createdBy = %q", evt.CreatedBy)
	}
}

func TestParseASGEvent(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances_asg.json"))
	if err != nil || evt == nil {
		t.Fatalf("Parse: evt=%v err=%v", evt, err)
	}
	if !evt.IsASGManaged() {
		t.Error("AutoScaling caller event should be ASG-managed")
	}
}

func TestParseMalformed(t *testing.T) {
	_, err := Parse(loadFixture(t, "malformed.txt"))
	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	var malformed *errs.MalformedError
	if !asMalformed(err, &malformed) {
		t.Fatalf("expected MalformedError, got %T: %v", err, err)
	}
	if errs.Classify(err) != errs.Permanent {
		t.Error("malformed errors must classify as permanent")
	}
}

func TestParseOtherEventTypeIsIgnored(t *testing.T) {
	evt, err := Parse(loadFixture(t, "other_event_type.json"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if evt != nil {
		t.Errorf("expected nil (ignored) for non-CloudTrail detail-type, got %+v", evt)
	}
}

func TestParseEmptyBody(t *testing.T) {
	_, err := Parse([]byte(""))
	if err == nil {
		t.Fatal("expected error for empty body")
	}
	if errs.Classify(err) != errs.Permanent {
		t.Error("empty body must be permanent")
	}
}

func TestParseMissingDetail(t *testing.T) {
	_, err := Parse([]byte(`{"version":"0","id":"x","source":"aws.ec2","account":"1"}`))
	if err == nil {
		t.Fatal("expected error when detail missing")
	}
}

func TestParseUnknownEventNameIgnored(t *testing.T) {
	body := []byte(`{
      "version":"0","id":"x","detail-type":"AWS API Call via CloudTrail",
      "source":"aws.ec2","account":"111111111111","region":"us-east-1",
      "detail":{"eventName":"DescribeInstances","awsRegion":"us-east-1",
        "userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/a"},
        "responseElements":{}}}`)
	evt, err := Parse(body)
	if err != nil || evt != nil {
		t.Fatalf("expected ignored event, got evt=%v err=%v", evt, err)
	}
}

// asMalformed is a tiny errors.As wrapper to keep imports minimal.
func asMalformed(err error, target **errs.MalformedError) bool {
	return errorAs(err, target)
}

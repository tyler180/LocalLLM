package resolver

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/models"
)

func loadEvent(t *testing.T, path string) models.CloudTrailEvent {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/" + path)
	if err != nil {
		t.Fatal(err)
	}
	var env models.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	var ct models.CloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		t.Fatal(err)
	}
	return ct
}

func TestResolveRunInstances(t *testing.T) {
	ct := loadEvent(t, "runinstances_multi.json")
	r, err := Resolve(ct)
	if err != nil {
		t.Fatal(err)
	}
	if r.AccountID != "111111111111" {
		t.Errorf("account = %q", r.AccountID)
	}
	if r.Region != "us-east-1" {
		t.Errorf("region = %q", r.Region)
	}
	if r.Caller != "assumed-role/PlatformAdmin/session-20261228" {
		t.Errorf("caller = %q", r.Caller)
	}
	if r.ASGManaged {
		t.Error("not an ASG event")
	}
}

func TestResolveVolumeAndDB(t *testing.T) {
	v := loadEvent(t, "createvolume.json")
	rv, err := Resolve(v)
	if err != nil {
		t.Fatal(err)
	}
	if rv.Caller != "iam-user/tyler" {
		t.Errorf("volume caller = %q", rv.Caller)
	}

	db := loadEvent(t, "createdbinstance.json")
	rd, err := Resolve(db)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Caller != "assumed-role/DbAdminRole/db-migrate-session" {
		t.Errorf("db caller = %q", rd.Caller)
	}
	if rd.AccountID != "222222222222" || rd.Region != "eu-west-1" {
		t.Errorf("db acct/region = %s/%s", rd.AccountID, rd.Region)
	}
}

func TestResolveASGManaged(t *testing.T) {
	ct := loadEvent(t, "asg_instance.json")
	r, err := Resolve(ct)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ASGManaged || r.ASGGroup != "web-asg-1" {
		t.Errorf("ASG detection failed: managed=%v group=%q", r.ASGManaged, r.ASGGroup)
	}
}

func TestResolveMissingFields(t *testing.T) {
	ct := models.CloudTrailEvent{EventID: "e1", EventName: "RunInstances"}
	if _, err := Resolve(ct); err == nil {
		t.Error("expected error for missing recipientAccountId")
	}
	ct.RecipientAccount = "111111111111"
	if _, err := Resolve(ct); err == nil {
		t.Error("expected error for missing awsRegion")
	}
}

func TestCallerFromIdentity(t *testing.T) {
	cases := []struct {
		id   models.UserIdentity
		want string
	}{
		{models.UserIdentity{Type: "AssumedRole", ARN: "arn:aws:sts::1:assumed-role/R/S"}, "assumed-role/R/S"},
		{models.UserIdentity{Type: "IAMUser", ARN: "arn:aws:iam::1:user/bob"}, "iam-user/bob"},
		{models.UserIdentity{Type: "Root", AccountID: "1"}, "root-account/1"},
	}
	for _, tc := range cases {
		if got := CallerFromIdentity(tc.id); got != tc.want {
			t.Errorf("%+v -> %q, want %q", tc.id, got, tc.want)
		}
	}
}

func TestExistingTagsFromRequest(t *testing.T) {
	ct := loadEvent(t, "runinstances_multi.json")
	tags := ExistingTagsFromRequest(ct)
	if tags["managedby"] != "platform-team" {
		t.Errorf("managedby = %q", tags["managedby"])
	}
	if tags["Name"] != "web-server" {
		t.Errorf("Name = %q", tags["Name"])
	}

	db := loadEvent(t, "createdbinstance.json")
	dbTags := ExistingTagsFromRequest(db)
	if dbTags["managedby"] != "data-team" {
		t.Errorf("rds managedby = %q", dbTags["managedby"])
	}
}

func TestClassifyRunInstancesMultipleTargets(t *testing.T) {
	ct := loadEvent(t, "runinstances_multi.json")
	kind, targets := models.Classify(ct)
	if kind != models.ItemEC2Run {
		t.Fatalf("kind = %v", kind)
	}
	if len(targets) != 3 {
		t.Fatalf("want 3 instance targets, got %d", len(targets))
	}
	ids := map[string]bool{}
	for _, tg := range targets {
		ids[tg.ResourceID] = true
		if tg.Kind != "EC2Instance" {
			t.Errorf("kind = %q", tg.Kind)
		}
	}
	for _, want := range []string{"i-0aaa1111111111aaa", "i-0bbb2222222222bbb", "i-0ccc3333333333ccc"} {
		if !ids[want] {
			t.Errorf("missing target %s", want)
		}
	}
}

package events

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(data)
}

func TestFromSQSBody_RunInstancesMultiple(t *testing.T) {
	p, err := FromSQSBody("msg-1", loadFixture(t, "run-instances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.EventName != "RunInstances" || p.Account != "111122223333" || p.Region != "us-east-1" {
		t.Fatalf("unexpected parse: %+v", p)
	}
	if len(p.Resources) != 3 {
		t.Fatalf("expected 3 instances, got %d", len(p.Resources))
	}
	if p.Resources[0].ID != "i-0aaa11112222bbbbb" || p.Resources[2].Kind != "ec2:instance" {
		t.Fatalf("unexpected resources: %+v", p.Resources)
	}
	if p.AsManaged {
		t.Fatal("plain RunInstances should not be managed")
	}
	// assumed-role caller
	if p.CreatedBy != "role:tag-deployer" {
		t.Fatalf("createdby = %q, want role:tag-deployer", p.CreatedBy)
	}
}

func TestFromSQSBody_CreateVolume(t *testing.T) {
	p, err := FromSQSBody("msg-2", loadFixture(t, "create-volume.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.Resources) != 1 || p.Resources[0].Kind != "ec2:volume" || p.Resources[0].ID != "vol-0deadbeefcafe1234" {
		t.Fatalf("unexpected parse: %+v", p)
	}
	if p.CreatedBy != "user:ci-deployer" {
		t.Fatalf("createdby = %q", p.CreatedBy)
	}
}

func TestFromSQSBody_CreateDBInstance(t *testing.T) {
	p, err := FromSQSBody("msg-3", loadFixture(t, "create-dbinstance.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.Resources) != 1 || p.Resources[0].Kind != "rds:dbinstance" || p.Resources[0].ID != "orders-db-prod" {
		t.Fatalf("unexpected parse: %+v", p)
	}
	if p.Account != "444455556666" {
		t.Fatalf("account = %q", p.Account)
	}
}

func TestFromSQSBody_AutoScalingManaged(t *testing.T) {
	p, err := FromSQSBody("msg-4", loadFixture(t, "asg-runinstances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !p.AsManaged {
		t.Fatal("ASG-created instances must be flagged managed")
	}
}

func TestFromSQSBody_SNSWrapped(t *testing.T) {
	inner := loadFixture(t, "create-volume.json")
	wrapped, err := json.Marshal(map[string]string{"Message": inner})
	if err != nil {
		t.Fatal(err)
	}
	p, err := FromSQSBody("msg-5", string(wrapped))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.Resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(p.Resources))
	}
}

func TestFromSQSBody_Malformed(t *testing.T) {
	cases := map[string]string{
		"not json":          "hello",
		"empty detail":      `{"detail-type":"AWS API Call via CloudTrail","detail":"{}"}`,
		"wrong type":        `{"detail-type":"Something Else","detail":"{}"}`,
		"unsupported event": `{"detail-type":"AWS API Call via CloudTrail","detail":{"eventSource":"s3.amazonaws.com","eventName":"PutObject","awsRegion":"us-east-1","userIdentity":{"accountId":"1"}}}`,
		"missing region":    `{"detail-type":"AWS API Call via CloudTrail","detail":{"eventSource":"ec2.amazonaws.com","eventName":"CreateVolume","userIdentity":{"accountId":"1"}}}`,
	}
	for name, body := range cases {
		if _, err := FromSQSBody("m", body); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDerivedCreatedBy(t *testing.T) {
	cases := []struct {
		ui   UserIdentity
		want string
	}{
		{UserIdentity{Arn: "arn:aws:sts::111122223333:assumed-role/tag-deployer/session-1",
			SessionContext: &SessionContext{SessionIssuer: &SessionIssuer{Arn: "arn:aws:iam::111122223333:role/tag-deployer"}}},
			"role:tag-deployer"},
		{UserIdentity{Arn: "arn:aws:iam::111122223333:user/ci-deployer", Type: "IAMUser"}, "user:ci-deployer"},
		{UserIdentity{Arn: "arn:aws:iam::111122223333:root", Type: "Root", AccountID: "111122223333"}, "account:111122223333"},
		{UserIdentity{Arn: "arn:aws:sts::111122223333:assumed-role/r-svc/s", AccountID: "111122223333"}, "role:r-svc"},
	}
	for _, c := range cases {
		ui := c.ui
		if got := DerivedCreatedBy(&ui); got != c.want {
			t.Errorf("%s: got %q want %q", ui.Arn, got, c.want)
		}
	}
}

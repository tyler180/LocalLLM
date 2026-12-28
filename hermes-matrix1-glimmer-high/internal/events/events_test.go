package events

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseRunInstancesMultiple(t *testing.T) {
	ev, err := Parse(loadFixture(t, "ec2-runinstances-multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.AccountID != "111111111111" || ev.Region != "us-east-1" {
		t.Fatalf("account/region = %s/%s", ev.AccountID, ev.Region)
	}
	if ev.ResourceType != ResourceEC2Instance {
		t.Fatalf("type = %s", ev.ResourceType)
	}
	if !reflect.DeepEqual(ev.ResourceIDs, []string{"i-0aaa1111", "i-0bbb2222"}) {
		t.Fatalf("ids = %v", ev.ResourceIDs)
	}
	// Assumed role: sessionIssuer role ARN, not the session ARN.
	if ev.CreatedBy != "arn:aws:iam::111111111111:role/deploy-role" {
		t.Fatalf("createdby = %q", ev.CreatedBy)
	}
}

func TestParseEBSAndRDS(t *testing.T) {
	ev, err := Parse(loadFixture(t, "ebs-create-volume.json"))
	if err != nil {
		t.Fatalf("Parse EBS: %v", err)
	}
	if ev.ResourceType != ResourceEBSVolume || ev.ResourceIDs[0] != "vol-0ccc3333" {
		t.Fatalf("ebs ev = %+v", ev)
	}
	if ev.AccountID != "222222222222" || ev.Region != "us-west-2" {
		t.Fatalf("ebs account/region = %s/%s", ev.AccountID, ev.Region)
	}
	// AWSAccount caller: createdby is the account id.
	if ev.CreatedBy != "222222222222" {
		t.Fatalf("ebs createdby = %q", ev.CreatedBy)
	}

	ev, err = Parse(loadFixture(t, "rds-createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse RDS: %v", err)
	}
	if ev.ResourceType != ResourceRDSInstance || ev.ResourceIDs[0] != "orders-db" {
		t.Fatalf("rds ev = %+v", ev)
	}
	if ev.CreatedBy != "arn:aws:iam::333333333333:role/db-deploy" {
		t.Fatalf("rds createdby = %q", ev.CreatedBy)
	}
}

func TestParseResponseOnlyFallback(t *testing.T) {
	// requestParameters without identifiers; responseElements carries them.
	body := `{"id":"evt-1","account":"111111111111","region":"us-east-1","detail":{
	  "eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1",
	  "recipientAccountId":"111111111111",
	  "userIdentity":{"type":"AWSAccount","accountId":"111111111111"},
	  "requestParameters":{},"responseElements":{"volumeId":"vol-9"}} }`
	ev, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.ResourceIDs[0] != "vol-9" {
		t.Fatalf("ids = %v", ev.ResourceIDs)
	}
}

func TestParseMalformedAndUnsupported(t *testing.T) {
	for name, body := range map[string]string{
		"empty":           "",
		"bad json":        "{not json",
		"no detail":       `{"id":"x"}`,
		"unsupported":     `{"id":"x","account":"111111111111","region":"us-east-1","detail":{"eventName":"DescribeInstances","awsRegion":"us-east-1","recipientAccountId":"111111111111","userIdentity":{"type":"AWSAccount","accountId":"111111111111"}}}`,
		"errorCode":       `{"id":"x","account":"111111111111","region":"us-east-1","detail":{"eventName":"RunInstances","awsRegion":"us-east-1","errorCode":"InvalidParameter","recipientAccountId":"111111111111","userIdentity":{"type":"AWSAccount","accountId":"111111111111"},"requestParameters":{"instancesSet":{"items":[{"instanceId":"i-1"}]}}}}`,
		"no userIdentity": `{"id":"x","account":"111111111111","region":"us-east-1","detail":{"eventName":"RunInstances","awsRegion":"us-east-1","recipientAccountId":"111111111111","requestParameters":{"instancesSet":{"items":[{"instanceId":"i-1"}]}}}}`,
	} {
		if _, err := Parse(body); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func TestDeriveCreatedByVariants(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"assumed role session issuer", `{"type":"AssumedRole","arn":"arn:aws:sts::111111111111:assumed-role/r/s","accountId":"111111111111","sessionContext":{"sessionIssuer":{"type":"Role","accountId":"111111111111","arn":"arn:aws:iam::111111111111:role/r"}}}`, "arn:aws:iam::111111111111:role/r"},
		{"assumed role fallback to arn", `{"type":"AssumedRole","arn":"arn:aws:sts::111111111111:assumed-role/r/s","accountId":"111111111111"}`, "arn:aws:sts::111111111111:assumed-role/r/s"},
		{"iam user", `{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/alice","accountId":"111111111111","principalId":"alice"}`, "arn:aws:iam::111111111111:user/alice"},
		{"aws account", `{"type":"AWSAccount","accountId":"999999999999"}`, "999999999999"},
	}
	for _, c := range cases {
		got, _, err := DeriveCreatedBy(json.RawMessage(c.raw))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	if _, _, err := DeriveCreatedBy(nil); err == nil {
		t.Error("nil userIdentity should error")
	}
}

package events

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMultiple(t *testing.T) {
	ev, err := Parse(readFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != "RunInstances" {
		t.Errorf("EventName = %q", ev.EventName)
	}
	if ev.AccountID != "111111111111" {
		t.Errorf("AccountID = %q, want 111111111111", ev.AccountID)
	}
	if ev.AWSRegion != "us-east-1" {
		t.Errorf("AWSRegion = %q", ev.AWSRegion)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("Resources = %+v, want 2 instances", ev.Resources)
	}
	for _, r := range ev.Resources {
		if r.Type != ResourceInstance {
			t.Errorf("resource type = %q", r.Type)
		}
	}
	if ev.Resources[0].ID != "i-0aaa1111aaa1111aa" || ev.Resources[1].ID != "i-0bbb2222bbb2222bb" {
		t.Errorf("resource IDs = %+v", ev.Resources)
	}
	if ev.Caller.Type != "AssumedRole" {
		t.Errorf("Caller.Type = %q", ev.Caller.Type)
	}
	if ev.EnvelopeID != "evt-0001-runinstances" {
		t.Errorf("EnvelopeID = %q", ev.EnvelopeID)
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(readFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].Type != ResourceVolume || ev.Resources[0].ID != "vol-0ccc3333ccc3333cc" {
		t.Fatalf("Resources = %+v", ev.Resources)
	}
	if ev.AccountID != "222222222222" || ev.AWSRegion != "eu-west-1" {
		t.Errorf("account/region = %q/%q", ev.AccountID, ev.AWSRegion)
	}
	if ev.Caller.UserName != "alice" {
		t.Errorf("Caller.UserName = %q", ev.Caller.UserName)
	}
}

func TestParseCreateDBInstanceRoleChaining(t *testing.T) {
	ev, err := Parse(readFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].Type != ResourceDBInst || ev.Resources[0].ID != "orders-prod-1" {
		t.Fatalf("Resources = %+v", ev.Resources)
	}
	if ev.Caller.SessionIssuerARN != "arn:aws:iam::333333333333:role/OrgBaselineRole" {
		t.Errorf("SessionIssuerARN = %q", ev.Caller.SessionIssuerARN)
	}
}

func TestParseFailedAPIcall(t *testing.T) {
	_, err := Parse(readFixture(t, "failedapicall.json"))
	if !errors.Is(err, ErrFailedAPICall) {
		t.Fatalf("err = %v, want ErrFailedAPICall", err)
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string]string{
		"not json":       `{not json`,
		"missing detail": `{"id":"x"}`,
		"null detail":    `{"id":"x","detail":null}`,
		"no eventName":   `{"id":"x","detail":{"awsRegion":"us-east-1"}}`,
		"unsupported":    `{"id":"x","detail":{"eventName":"DescribeInstances"}}`,
		"empty response": `{"id":"x","detail":{"eventName":"CreateVolume","responseElements":{}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(body))
			if err == nil {
				t.Fatal("expected error")
			}
			if name == "unsupported" {
				if !errors.Is(err, ErrUnsupportedEvent) {
					t.Fatalf("err = %v, want ErrUnsupportedEvent", err)
				}
				return
			}
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestAccountFromARNFallback(t *testing.T) {
	body := `{"id":"x","account":"","detail":{"eventName":"CreateVolume","awsRegion":"us-east-1","userIdentity":{"arn":"arn:aws:iam::999999999999:user/x"},"responseElements":{"volumeId":"vol-1"}}}`
	ev, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.AccountID != "999999999999" {
		t.Errorf("AccountID = %q, want fallback from ARN", ev.AccountID)
	}
}

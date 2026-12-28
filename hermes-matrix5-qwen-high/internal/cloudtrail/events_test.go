package cloudtrail

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("load fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMultiple(t *testing.T) {
	ev, err := Parse(loadFixture(t, "runinstances_multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != EventRunInstances {
		t.Errorf("eventName = %q", ev.EventName)
	}
	if ev.AccountID() != "111111111111" {
		t.Errorf("AccountID = %q", ev.AccountID())
	}
	if ev.AWSRegion != "us-east-1" {
		t.Errorf("AWSRegion = %q", ev.AWSRegion)
	}
	ids := ev.ResourceIDs()
	if len(ids) != 2 || ids[0] != "i-0abcdef1234567890" || ids[1] != "i-0abcdef0987654321" {
		t.Errorf("ResourceIDs = %v, want two instance ids", ids)
	}
	if ASGManaged(ev) {
		t.Error("ASGManaged = true for a normal RunInstances event")
	}
	tags := ev.CreationTags()
	if len(tags) != 1 || tags[0].Key != "Name" || tags[0].Value != "web-tier" {
		t.Errorf("CreationTags = %v", tags)
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != EventCreateVolume {
		t.Errorf("eventName = %q", ev.EventName)
	}
	if ev.AccountID() != "222222222222" {
		t.Errorf("AccountID = %q", ev.AccountID())
	}
	ids := ev.ResourceIDs()
	if len(ids) != 1 || ids[0] != "vol-0fedcba9876543210" {
		t.Errorf("ResourceIDs = %v", ids)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(loadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != EventCreateDBInstance {
		t.Errorf("eventName = %q", ev.EventName)
	}
	// Account must come from the resource ARN, which is authoritative.
	if ev.AccountID() != "333333333333" {
		t.Errorf("AccountID = %q", ev.AccountID())
	}
	if ev.DBInstanceARN() != "arn:aws:rds:eu-west-1:333333333333:db:orders-db-prod" {
		t.Errorf("DBInstanceARN = %q", ev.DBInstanceARN())
	}
	ids := ev.ResourceIDs()
	if len(ids) != 1 || ids[0] != "orders-db-prod" {
		t.Errorf("ResourceIDs = %v", ids)
	}
	tags := ev.CreationTags()
	if len(tags) != 1 || tags[0].Key != "Name" || tags[0].Value != "orders-db" {
		t.Errorf("CreationTags = %v", tags)
	}
}

func TestASGManagedDetection(t *testing.T) {
	ev, err := Parse(loadFixture(t, "runinstances_asg.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !ASGManaged(ev) {
		t.Error("ASGManaged = false for autoscaling-launched instance")
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string]string{
		"not json":        `{"this is not valid json`,
		"empty body":      ``,
		"missing name":    `{"eventID": "x"}`,
		"missing eventid": `{"eventName": "RunInstances", "awsRegion": "us-east-1"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(body)); err == nil {
				t.Error("Parse succeeded on malformed input")
			}
		})
	}
}

func TestParseFailedAPICall(t *testing.T) {
	body := []byte(`{
		"eventID": "abc", "eventName": "RunInstances", "awsRegion": "us-east-1",
		"errorMessage": "Client.InternalError: API error"
	}`)
	_, err := Parse(body)
	if !errors.Is(err, ErrFailedEvent) {
		t.Errorf("err = %v, want ErrFailedEvent", err)
	}
}

func TestParseUnsupportedEvent(t *testing.T) {
	body := []byte(`{
		"eventID": "abc", "eventName": "DescribeInstances", "awsRegion": "us-east-1"
	}`)
	_, err := Parse(body)
	if !errors.Is(err, ErrUnsupportedEvent) {
		t.Errorf("err = %v, want ErrUnsupportedEvent", err)
	}
}

func TestParseEventBridgeEnvelope(t *testing.T) {
	raw := loadFixture(t, "runinstances_multi.json")
	envelope := []byte(`{"version":"0","detail-type":"AWS API Call via CloudTrail","detail":` + string(raw) + `}`)
	ev, err := Parse(envelope)
	if err != nil {
		t.Fatalf("Parse envelope: %v", err)
	}
	if ev.EventName != EventRunInstances || len(ev.ResourceIDs()) != 2 {
		t.Errorf("envelope parse mismatch: %v", ev.EventName)
	}
}

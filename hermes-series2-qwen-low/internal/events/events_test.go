package events

import (
	"os"
	"path/filepath"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMulti(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances-multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if evt.Kind != KindRunInstances {
		t.Errorf("Kind = %v, want RunInstances", evt.Kind)
	}
	if len(evt.ResourceIDs) != 2 {
		t.Fatalf("ResourceIDs = %v, want 2 instances", evt.ResourceIDs)
	}
	if evt.ResourceIDs[0] != "i-0aaa1111bbbb2222" || evt.ResourceIDs[1] != "i-0ccc3333dddd4444" {
		t.Errorf("unexpected ResourceIDs: %v", evt.ResourceIDs)
	}
	if evt.AccountID != "111111111111" {
		t.Errorf("AccountID = %q", evt.AccountID)
	}
	if evt.Region != "us-east-1" {
		t.Errorf("Region = %q", evt.Region)
	}
	want := "assumed-role:TerrformDeployRole/platform-deploy"
	if evt.Caller != want {
		t.Errorf("Caller = %q, want %q", evt.Caller, want)
	}
	if evt.ASGManaged {
		t.Error("ASGManaged = true, want false")
	}
	if evt.EventID == "" {
		t.Error("EventID is empty")
	}
}

func TestParseASGManagedSkipped(t *testing.T) {
	evt, err := Parse(loadFixture(t, "runinstances-asg.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !evt.ASGManaged {
		t.Fatal("ASGManaged = false, want true")
	}
	if len(evt.ResourceIDs) != 1 || evt.ResourceIDs[0] != "i-0asg5555eeee6666" {
		t.Errorf("ResourceIDs = %v", evt.ResourceIDs)
	}
}

func TestParseCreateVolume(t *testing.T) {
	evt, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if evt.Kind != KindCreateVolume {
		t.Errorf("Kind = %v", evt.Kind)
	}
	if len(evt.ResourceIDs) != 1 || evt.ResourceIDs[0] != "vol-0fff7777aaaa8888" {
		t.Errorf("ResourceIDs = %v", evt.ResourceIDs)
	}
	if evt.Caller != "iam-user:ci-runner" {
		t.Errorf("Caller = %q", evt.Caller)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	evt, err := Parse(loadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if evt.Kind != KindCreateDBInstance {
		t.Errorf("Kind = %v", evt.Kind)
	}
	if len(evt.ResourceIDs) != 1 || evt.ResourceIDs[0] != "orders-prod-01" {
		t.Errorf("ResourceIDs = %v", evt.ResourceIDs)
	}
	if evt.AccountID != "333333333333" || evt.Region != "eu-west-1" {
		t.Errorf("account/region = %s/%s", evt.AccountID, evt.Region)
	}
	tags := RequestTags(evt.Raw)
	if tags["name"] != "orders-prod-01" {
		t.Errorf("RequestTags = %v", tags)
	}
}

func TestParseUnsupported(t *testing.T) {
	_, err := Parse(loadFixture(t, "unsupported.json"))
	if err == nil {
		t.Fatal("expected error for unsupported event")
	}
}

func TestParseFailedAPI(t *testing.T) {
	evt, err := Parse(loadFixture(t, "failed-api.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !evt.Failed {
		t.Fatal("Failed = false, want true")
	}
	if evt.Raw.ErrorCode != "AuthFailure" {
		t.Errorf("ErrorCode = %q", evt.Raw.ErrorCode)
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string]string{
		"not json":         `this is { not json`,
		"empty detail":     `{"id":"x","account":"1"}`,
		"no eventName":     `{"id":"x","account":"1","detail":{"eventSource":"ec2.amazonaws.com"}}`,
		"detail wrongtype": `{"id":"x","account":"1","detail":{"eventName":123}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(body)); err == nil {
				t.Fatal("expected ErrMalformed")
			}
		})
	}
}

func TestParseDetailAsString(t *testing.T) {
	// Some EventBridge configurations deliver detail as a JSON-encoded string.
	body := `{"id":"evt-str-1","account":"111111111111","region":"us-east-1","detail":"{\"eventName\":\"CreateVolume\",\"eventSource\":\"ec2.amazonaws.com\",\"awsRegion\":\"us-east-1\",\"userIdentity\":{\"type\":\"IAMUser\",\"arn\":\"arn:aws:iam::111111111111:user/x\"},\"responseElements\":{\"volumeId\":\"vol-str-1\"},\"requestID\":\"req-1\"}"}`
	evt, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(evt.ResourceIDs) != 1 || evt.ResourceIDs[0] != "vol-str-1" {
		t.Errorf("ResourceIDs = %v", evt.ResourceIDs)
	}
}

func TestDeriveCallerShapes(t *testing.T) {
	cases := []struct {
		ui   UserIdentity
		want string
	}{
		{UserIdentity{Type: "AssumedRole", ARN: "arn:aws:sts::1:assumed-role/MyRole/sess-1"}, "assumed-role:MyRole/sess-1"},
		{UserIdentity{Type: "AssumedRole", ARN: "arn:aws:sts::1:assumed-role/MyRole"}, "assumed-role:MyRole"},
		{UserIdentity{Type: "AWS", ARN: "arn:aws:iam::123456789012:root"}, "root-account:123456789012"},
		{UserIdentity{Type: "IAMUser", ARN: "arn:aws:iam::1:user/alice"}, "iam-user:alice"},
		{UserIdentity{Type: "Service", PrincipalID: "lambda.amazonaws.com"}, "lambda.amazonaws.com"},
	}
	for _, c := range cases {
		if got := DeriveCaller(c.ui); got != c.want {
			t.Errorf("DeriveCaller(%+v) = %q, want %q", c.ui, got, c.want)
		}
	}
}

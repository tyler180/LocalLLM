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
		t.Fatalf("loading fixture %s: %v", name, err)
	}
	return data
}

func TestParseMessage_RunInstancesMulti(t *testing.T) {
	events, err := ParseMessage(loadFixture(t, "runinstances-multi.json"))
	if err != nil {
		t.Fatalf("ParseMessage: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	targets, err := ExtractTargets(events[0])
	if err != nil {
		t.Fatalf("ExtractTargets: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("expected 2 instances from RunInstances, got %d", len(targets))
	}
	ids := map[string]bool{targets[0].ID: true, targets[1].ID: true}
	if !ids["i-0aaa1111bbbb2222"] || !ids["i-0ccc3333dddd4444"] {
		t.Errorf("unexpected instance IDs: %v", ids)
	}
	for _, tg := range targets {
		if tg.Type != ResourceEC2Instance {
			t.Errorf("expected ec2-instance, got %s", tg.Type)
		}
		if tg.Region != "us-east-1" {
			t.Errorf("expected us-east-1, got %s", tg.Region)
		}
		if tg.AccountID != "111111111111" {
			t.Errorf("expected account 111111111111, got %s", tg.AccountID)
		}
		// caller must resolve to the role ARN, not the STS session ARN
		if tg.CallerARN != "arn:aws:iam::111111111111:role/PlatformDeployRole" {
			t.Errorf("unexpected caller: %s", tg.CallerARN)
		}
		if tg.RequestTags["Name"] != "web-tier" {
			t.Errorf("request tags not parsed: %v", tg.RequestTags)
		}
	}
}

func TestParseMessage_CreateVolume(t *testing.T) {
	events, err := ParseMessage(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("ParseMessage: %v", err)
	}
	targets, err := ExtractTargets(events[0])
	if err != nil {
		t.Fatalf("ExtractTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "vol-0deadbeef01234567" {
		t.Fatalf("unexpected targets: %+v", targets)
	}
	if targets[0].Type != ResourceEBSVolume {
		t.Errorf("expected ebs-volume, got %s", targets[0].Type)
	}
	if targets[0].Region != "eu-west-1" {
		t.Errorf("expected eu-west-1, got %s", targets[0].Region)
	}
	if targets[0].RequestTags["managedby"] != "terraform" {
		t.Errorf("tagSet not parsed: %v", targets[0].RequestTags)
	}
}

func TestParseMessage_CreateDBInstance(t *testing.T) {
	events, err := ParseMessage(loadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("ParseMessage: %v", err)
	}
	targets, err := ExtractTargets(events[0])
	if err != nil {
		t.Fatalf("ExtractTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "analytics-warehouse-01" {
		t.Fatalf("unexpected targets: %+v", targets)
	}
	if targets[0].Type != ResourceRDSInstance {
		t.Errorf("expected rds-instance, got %s", targets[0].Type)
	}
	if targets[0].CallerARN != "arn:aws:iam::333333333333:role/DataAnalystRole" {
		t.Errorf("assumed-role caller not normalized: %s", targets[0].CallerARN)
	}
}

func TestParseMessage_ASGInstanceSkippedFlag(t *testing.T) {
	events, err := ParseMessage(loadFixture(t, "runinstances-asg.json"))
	if err != nil {
		t.Fatalf("ParseMessage: %v", err)
	}
	targets, err := ExtractTargets(events[0])
	if err != nil {
		t.Fatalf("ExtractTargets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	if !targets[0].ASGManaged {
		t.Error("expected ASGManaged=true for autoscaling-tagged instance")
	}
}

func TestParseMessage_BatchedEntries(t *testing.T) {
	body := []byte(`{"Entries":[` +
		string(loadFixture(t, "createvolume.json")) + `,` +
		string(loadFixture(t, "createdbinstance.json")) + `]}`)
	events, err := ParseMessage(body)
	if err != nil {
		t.Fatalf("ParseMessage: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
}

func TestParseMessage_WrappedDetail(t *testing.T) {
	body := []byte(`{"version":"0","detail":` + string(loadFixture(t, "createvolume.json")) + `}`)
	events, err := ParseMessage(body)
	if err != nil {
		t.Fatalf("ParseMessage: %v", err)
	}
	if len(events) != 1 || events[0].EventName != "CreateVolume" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestParseMessage_Malformed(t *testing.T) {
	cases := map[string][]byte{
		"not json":    []byte(`{{{`),
		"empty":       []byte(``),
		"null bytes":  {0, 0},
		"bad entries": []byte(`{"Entries": "nope"}`),
		"bad detail":  []byte(`{"detail": 42}`),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseMessage(body); err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}

func TestSupported(t *testing.T) {
	yes := CloudTrailEvent{EventSource: "ec2.amazonaws.com", EventName: "RunInstances"}
	no := CloudTrailEvent{EventSource: "ec2.amazonaws.com", EventName: "TerminateInstances"}
	rds := CloudTrailEvent{EventSource: "rds.amazonaws.com", EventName: "CreateDBInstance"}
	rdsNo := CloudTrailEvent{EventSource: "rds.amazonaws.com", EventName: "ModifyDBInstance"}
	if !yes.Supported() || no.Supported() || !rds.Supported() || rdsNo.Supported() {
		t.Error("Supported() classification wrong")
	}
}

func TestNormalizePrincipalARN(t *testing.T) {
	cases := []struct{ in, want string }{
		{
			"arn:aws:sts::111111111111:assumed-role/MyRole/session-1",
			"arn:aws:iam::111111111111:role/MyRole",
		},
		{
			"arn:aws-us-gov:sts::123456789012:assumed-role/Admin/x",
			"arn:aws-us-gov:iam::123456789012:role/Admin",
		},
		{
			"arn:aws:iam::111111111111:user/ci-bot",
			"arn:aws:iam::111111111111:user/ci-bot",
		},
		{"garbage", "garbage"},
	}
	for _, c := range cases {
		if got := NormalizePrincipalARN(c.in); got != c.want {
			t.Errorf("NormalizePrincipalARN(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDeriveCaller_SessionIssuerWins(t *testing.T) {
	ui := UserIdentity{
		Arn: "arn:aws:sts::111111111111:assumed-role/OuterRole/sess",
		SessionContext: &SessionContext{
			SessionIssuer: SessionIssuer{Arn: "arn:aws:iam::111111111111:role/InnerRole"},
		},
	}
	if got := DeriveCaller(ui); got != "arn:aws:iam::111111111111:role/InnerRole" {
		t.Errorf("expected session issuer ARN, got %s", got)
	}
}

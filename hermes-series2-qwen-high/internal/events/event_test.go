package events

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func fixturePath(name string) string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "testdata", name)
}

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(fixturePath(name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseFixtures(t *testing.T) {
	cases := []struct {
		file      string
		eventName string
		account   string
		region    string
		eventID   string
	}{
		{"runinstances_single.json", "RunInstances", "111111111111", "us-east-1", "e1f2a3b4-1111-4c5d-8e9f-a0b1c2d3e4f5"},
		{"runinstances_multi.json", "RunInstances", "222222222222", "eu-west-1", "e1f2a3b4-aaaa-bbbb-cccc-dddddddddddd"},
		{"createvolume.json", "CreateVolume", "111111111111", "us-west-2", "c3d4e5f6-1111-2222-3333-444455556666"},
		{"createdbinstance.json", "CreateDBInstance", "333333333333", "ap-southeast-2", "f6e5d4c3-7777-8888-9999-aaaabbbbcccc"},
		{"runinstances_service_invoked.json", "RunInstances", "222222222222", "eu-west-1", "a1b2c3d4-5555-6666-7777-888899990000"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			env, d, err := Parse(loadFixture(t, tc.file))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if d.EventName != tc.eventName {
				t.Errorf("eventName = %q, want %q", d.EventName, tc.eventName)
			}
			if got := ResolveAccount(env, d); got != tc.account {
				t.Errorf("ResolveAccount = %q, want %q", got, tc.account)
			}
			if got := Region(env, d); got != tc.region {
				t.Errorf("Region = %q, want %q", got, tc.region)
			}
			if got := EventID(env, d); got != tc.eventID {
				t.Errorf("EventID = %q, want %q", got, tc.eventID)
			}
			if env.DetailType != DetailTypeAPICall {
				t.Errorf("detail-type = %q", env.DetailType)
			}
		})
	}
}

func TestParseRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"not json", `{broken`},
		{"empty", ``},
		{"missing detail", `{"id":"x","detail-type":"AWS API Call via CloudTrail"}`},
		{"missing eventName", `{"id":"x","detail":{"eventSource":"ec2.amazonaws.com"}}`},
		{"wrong detail type", `{"id":"x","detail-type":"Some Other Event","detail":{"eventName":"RunInstances"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Parse([]byte(tc.body)); err == nil {
				t.Error("expected error, got nil")
			}
		})
	}
}

func TestParseMissingDetailFixture(t *testing.T) {
	if _, _, err := Parse(loadFixture(t, "missing_detail.json")); err == nil {
		t.Error("expected error for envelope without detail")
	}
}

func TestParseMalformedFixture(t *testing.T) {
	if _, _, err := Parse(loadFixture(t, "malformed_message.txt")); err == nil {
		t.Error("expected error for malformed fixture")
	}
}

func TestResolveAccountPriority(t *testing.T) {
	env := &Envelope{Account: "999999999999"}

	// recipientAccountId wins
	d := &Detail{RecipientAccountID: "111111111111", UserIdentity: UserIdentity{AccountID: "222222222222"}}
	if got := ResolveAccount(env, d); got != "111111111111" {
		t.Errorf("recipientAccountId priority: got %q", got)
	}
	// then userIdentity.accountId
	d = &Detail{UserIdentity: UserIdentity{AccountID: "222222222222", ARN: "arn:aws:iam::333333333333:user/x"}}
	if got := ResolveAccount(env, d); got != "222222222222" {
		t.Errorf("accountId priority: got %q", got)
	}
	// then account from identity ARN
	d = &Detail{UserIdentity: UserIdentity{ARN: "arn:aws:sts::444444444444:assumed-role/R/s"}}
	if got := ResolveAccount(env, d); got != "444444444444" {
		t.Errorf("ARN priority: got %q", got)
	}
	// then session issuer ARN
	d = &Detail{UserIdentity: UserIdentity{
		ARN:            "not-an-arn",
		SessionContext: &SessionContext{SessionIssuer: &Issuer{ARN: "arn:aws:iam::555555555555:role/R"}},
	}}
	if got := ResolveAccount(env, d); got != "555555555555" {
		t.Errorf("session issuer priority: got %q", got)
	}
	// finally envelope account
	if got := ResolveAccount(env, &Detail{}); got != "999999999999" {
		t.Errorf("envelope fallback: got %q", got)
	}
}

func TestRegionFallback(t *testing.T) {
	env := &Envelope{Region: "eu-central-1"}
	if got := Region(env, &Detail{}); got != "eu-central-1" {
		t.Errorf("envelope region fallback: got %q", got)
	}
	if got := Region(env, &Detail{AWSRegion: "us-east-2"}); got != "us-east-2" {
		t.Errorf("detail region priority: got %q", got)
	}
}

func TestEventIDFallback(t *testing.T) {
	env := &Envelope{ID: "env-id"}
	if got := EventID(env, &Detail{}); got != "env-id" {
		t.Errorf("envelope id fallback: got %q", got)
	}
	if got := EventID(env, &Detail{EventID: "ct-id"}); got != "ct-id" {
		t.Errorf("eventID priority: got %q", got)
	}
}

func TestAccountFromARN(t *testing.T) {
	cases := map[string]string{
		"arn:aws:iam::123456789012:user/bob":               "123456789012",
		"arn:aws:sts::111122223333:assumed-role/R/session": "111122223333",
		"arn:aws-cn:iam::123456789012:role/R":              "123456789012",
		"not-an-arn":                                       "",
		"arn:aws:iam::12345":                               "",
		"":                                                 "",
	}
	for arn, want := range cases {
		if got := AccountFromARN(arn); got != want {
			t.Errorf("AccountFromARN(%q) = %q, want %q", arn, got, want)
		}
	}
}

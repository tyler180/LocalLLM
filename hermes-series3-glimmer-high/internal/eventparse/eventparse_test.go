package eventparse

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseFixtures(t *testing.T) {
	cases := []struct {
		file, source, name, account, region string
	}{
		{"ec2-runinstances.json", "ec2.amazonaws.com", "RunInstances", "111122223333", "us-west-2"},
		{"ec2-runinstances-multi.json", "ec2.amazonaws.com", "RunInstances", "222233334444", "us-east-1"},
		{"ec2-runinstances-asg.json", "ec2.amazonaws.com", "RunInstances", "111122223333", "us-west-2"},
		{"ebs-createvolume.json", "ec2.amazonaws.com", "CreateVolume", "333344445555", "eu-west-1"},
		{"rds-createdbinstance.json", "rds.amazonaws.com", "CreateDBInstance", "222233334444", "us-east-1"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "fixtures", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			ev, err := Parse(string(data))
			if err != nil {
				t.Fatal(err)
			}
			if ev.EventSource != tc.source || ev.EventName != tc.name {
				t.Fatalf("got %s/%s, want %s/%s", ev.EventSource, ev.EventName, tc.source, tc.name)
			}
			if got := ev.SourceAccount(); got != tc.account {
				t.Fatalf("SourceAccount = %q, want %q", got, tc.account)
			}
			if ev.Region != tc.region {
				t.Fatalf("Region = %q, want %q", ev.Region, tc.region)
			}
			if ev.EventID == "" {
				t.Fatal("EventID must be populated from the CloudTrail detail")
			}
		})
	}
}

func TestParseBareCloudTrailEvent(t *testing.T) {
	ev, err := Parse(`{"eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-west-2","userIdentity":{"accountId":"111122223333"},"recipientAccountId":"111122223333"}`)
	if err != nil {
		t.Fatal(err)
	}
	if ev.SourceAccount() != "111122223333" {
		t.Fatalf("SourceAccount = %q", ev.SourceAccount())
	}
}

func TestParseRejectsMalformedAndIncomplete(t *testing.T) {
	for _, body := range []string{"", "{not json", `{"detail":{}}`, `{"eventSource":"ec2.amazonaws.com"}`} {
		if _, err := Parse(body); err == nil {
			t.Fatalf("Parse(%q) must fail", body)
		}
	}
}

func TestSourceAccountFallsBackToCaller(t *testing.T) {
	ev, err := Parse(`{"eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-west-2","userIdentity":{"accountId":"111122223333"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if ev.SourceAccount() != "111122223333" {
		t.Fatalf("fallback SourceAccount = %q", ev.SourceAccount())
	}
}

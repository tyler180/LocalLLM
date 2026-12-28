package eventparse

import (
	"os"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseRunInstancesMulti(t *testing.T) {
	p, err := Parse(fixture(t, "ec2_run_instances_multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(p.ResourceIDs) != 2 || p.ResourceIDs[0] != "i-0aaa1111111111111" {
		t.Fatalf("ResourceIDs = %v", p.ResourceIDs)
	}
	if p.ResourceType != ResourceInstance || p.Region != "us-east-1" || p.AccountID != "111122223333" {
		t.Fatalf("parsed: %+v", p)
	}
	if want := "arn:aws:sts::111122223333:assumed-role/deploy-role/deploy-session-1"; p.Caller != want {
		t.Fatalf("Caller = %q, want %q", p.Caller, want)
	}
}

func TestParseCreateVolumeIAMUserCaller(t *testing.T) {
	p, err := Parse(fixture(t, "ec2_create_volume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.ResourceType != ResourceVolume || p.ResourceIDs[0] != "vol-0bbb1111111111111" {
		t.Fatalf("parsed: %+v", p)
	}
	if want := "arn:aws:iam::444455556666:user/alice"; p.Caller != want {
		t.Fatalf("Caller = %q, want %q", p.Caller, want)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	p, err := Parse(fixture(t, "rds_create_db_instance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.ResourceType != ResourceDBInstance || p.ResourceIDs[0] != "prod-db-01" {
		t.Fatalf("parsed: %+v", p)
	}
	if p.Caller == "" || !strings.Contains(p.Caller, "assumed-role/rds-deploy") {
		t.Fatalf("Caller = %q", p.Caller)
	}
}

func TestParseMalformed(t *testing.T) {
	for _, body := range []string{"not json", `{"detail": {}}`, `{}`} {
		if _, err := Parse(body); err == nil || !IsMalformed(err) {
			t.Fatalf("body %q: err=%v, want malformed", body, err)
		}
	}
}

func TestParseUnknownEvent(t *testing.T) {
	body := `{"id":"x","source":"aws.ec2","detail":{"eventSource":"ec2.amazonaws.com","eventName":"StopInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","accountId":"111122223333","userName":"bob"}}}`
	_, err := Parse(body)
	if _, ok := err.(UnknownEvent); !ok {
		t.Fatalf("err = %T %v, want UnknownEvent", err, err)
	}
}

func TestDeriveCallerVariants(t *testing.T) {
	if got := DeriveCaller(userIdentity{Type: "Root", AccountID: "999988887777"}); got != "arn:aws:iam::999988887777:root" {
		t.Fatalf("root caller = %q", got)
	}
	if got := DeriveCaller(userIdentity{Type: "AWSService", PrincipalID: "AWSService:ec2"}); got != "AWSService:ec2" {
		t.Fatalf("service caller = %q", got)
	}
	if got := DeriveCaller(userIdentity{Type: "AssumedRole", PrincipalID: "AROA:fallback"}); got != "AROA:fallback" {
		t.Fatalf("assumed fallback = %q", got)
	}
}

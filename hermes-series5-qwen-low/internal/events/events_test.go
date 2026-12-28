package events

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func load(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseRunInstancesMultiple(t *testing.T) {
	ev, err := Parse(load(t, "runinstances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev.EventName != "RunInstances" {
		t.Fatalf("eventName = %q", ev.EventName)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(ev.Resources))
	}
	if ev.Resources[0].Kind != "ec2-instance" || ev.Resources[0].ID != "i-0aaa1111bbbb2222" {
		t.Fatalf("unexpected first resource: %+v", ev.Resources[0])
	}
	if ev.Resources[1].ID != "i-0cccc3333dddd4444" {
		t.Fatalf("unexpected second resource: %+v", ev.Resources[1])
	}
	if ev.AccountID != "111111111111" || ev.Region != "us-east-1" {
		t.Fatalf("account/region = %q/%q", ev.AccountID, ev.Region)
	}
	if got := ev.RequestedBy["managedby"]; got != "team-platform" {
		t.Fatalf("managedby = %q", got)
	}
	// assumed role caller derivation
	if ev.DerivedCaller() != "OrganizationAccountAccessRole/ci-deploy" {
		t.Fatalf("derived caller = %q", ev.DerivedCaller())
	}
	if ev.SourceARN != "arn:aws:iam::111111111111:role/OrganizationAccountAccessRole" {
		t.Fatalf("source arn = %q", ev.SourceARN)
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(load(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].Kind != "ebs-volume" || ev.Resources[0].ID != "vol-0abc1234def567890" {
		t.Fatalf("unexpected resources: %+v", ev.Resources)
	}
	if ev.DerivedCaller() != "user/alice" {
		t.Fatalf("derived caller = %q", ev.DerivedCaller())
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(load(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(ev.Resources) != 1 || ev.Resources[0].Kind != "rds-instance" || ev.Resources[0].ID != "orders-db-prod" {
		t.Fatalf("unexpected resources: %+v", ev.Resources)
	}
	if ev.Resources[0].Name != "orders-db" {
		t.Fatalf("name = %q", ev.Resources[0].Name)
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string][]byte{
		"not json":          []byte("{invalid"),
		"missing detail":    []byte(`{"id":"x"}`),
		"bad requestParams": load(t, "malformed.json"),
		"api error event":   load(t, "apierror.json"),
		"empty":             []byte(``),
	}
	for name, body := range cases {
		_, err := Parse(body)
		if !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: expected ErrMalformed, got %v", name, err)
		}
	}
}

func TestParseUnsupportedEvent(t *testing.T) {
	body := []byte(`{
		"id":"x","source":"aws.s3","account":"111111111111","region":"us-east-1",
		"detail":{"eventID":"e1","eventName":"PutObject","awsRegion":"us-east-1",
		"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/x","accountId":"111111111111"}}
	}`)
	ev, err := Parse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(ev.Resources) != 0 {
		t.Fatalf("expected no resources, got %+v", ev.Resources)
	}
}

func TestDerivedCallerVariants(t *testing.T) {
	body := []byte(`{
		"id":"x","account":"1","region":"us-east-1",
		"detail":{"eventID":"e1","eventName":"RunInstances","awsRegion":"us-east-1",
		"requestParameters":{"minCount":1},
		"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::1:user/admin","accountId":"1"}}
	}`)
	ev, err := Parse(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ev.DerivedCaller() != "user/admin" {
		t.Fatalf("derived = %q", ev.DerivedCaller())
	}
}

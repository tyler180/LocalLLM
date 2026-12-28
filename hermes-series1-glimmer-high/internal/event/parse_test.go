package event

import (
	"errors"
	"os"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseRunInstancesMultiAssumedRole(t *testing.T) {
	ev, err := Parse(loadFixture(t, "runinstances-multi.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != "RunInstances" || ev.SourceAccount != "111122223333" || ev.Region != "us-east-1" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if len(ev.ResourceIDs) != 2 || ev.ResourceIDs[0] != "i-0aaaa111bbbb2222c" {
		t.Fatalf("ResourceIDs = %v", ev.ResourceIDs)
	}
	if got := ev.UserIdentity.CreatedBy(); got != "alice" {
		t.Fatalf("CreatedBy = %q, want alice (assumed-role session name)", got)
	}
}

func TestParseCreateVolumeIAMUser(t *testing.T) {
	ev, err := Parse(loadFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.ResourceKind != "volume" || len(ev.ResourceIDs) != 1 || ev.ResourceIDs[0] != "vol-0aaaa111bbbb2222c" {
		t.Fatalf("unexpected: %+v", ev)
	}
	if got := ev.UserIdentity.CreatedBy(); got != "bob" {
		t.Fatalf("CreatedBy = %q, want bob", got)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(loadFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.ResourceKind != "dbinstance" || ev.ResourceIDs[0] != "orders-db" {
		t.Fatalf("unexpected: %+v", ev)
	}
	if got := ev.UserIdentity.CreatedBy(); got != "carol" {
		t.Fatalf("CreatedBy = %q, want carol", got)
	}
}

func TestParseUnsupported(t *testing.T) {
	if _, err := Parse(loadFixture(t, "unsupported.json")); !errors.Is(err, ErrUnsupportedEvent) {
		t.Fatalf("expected ErrUnsupportedEvent, got %v", err)
	}
}

func TestParseMalformed(t *testing.T) {
	if _, err := Parse([]byte("{not json")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("expected ErrMalformed, got %v", err)
	}
	if _, err := Parse([]byte("")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("expected ErrMalformed for empty, got %v", err)
	}
}

func TestParseBareCloudTrailRecord(t *testing.T) {
	ev, err := Parse([]byte(`{"eventSource":"ec2.amazonaws.com","eventName":"CreateVolume","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","accountId":"444455556666","userName":"bob"},"requestParameters":{"volumeId":"vol-0123456789abcdef0"}}`))
	if err != nil {
		t.Fatalf("Parse bare: %v", err)
	}
	if ev.ResourceIDs[0] != "vol-0123456789abcdef0" {
		t.Fatalf("ResourceIDs = %v", ev.ResourceIDs)
	}
}

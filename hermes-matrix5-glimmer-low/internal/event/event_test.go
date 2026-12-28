package event_test

import (
	"os"
	"path/filepath"
	"testing"

	"tagpipeline/internal/event"
)

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestParseRunInstancesMultiple(t *testing.T) {
	p, err := event.Parse(loadFixture(t, "run_instances.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.Targets) != 2 {
		t.Fatalf("want 2 targets, got %d", len(p.Targets))
	}
	if p.Caller != "alice-session" {
		t.Fatalf("caller = %q, want alice-session", p.Caller)
	}
	if p.AccountID != "111111111111" || p.Region != "us-east-1" {
		t.Fatalf("account/region = %s/%s", p.AccountID, p.Region)
	}
}

func TestParseCreateVolume(t *testing.T) {
	p, err := event.Parse(loadFixture(t, "create_volume.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.Targets) != 1 || p.Targets[0].ID != "vol-0abc123" || p.Targets[0].Type != event.ResourceEBSVolume {
		t.Fatalf("unexpected targets: %+v", p.Targets)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	p, err := event.Parse(loadFixture(t, "create_db_instance.json"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(p.Targets) != 1 || p.Targets[0].ID != "orders-db" || p.Targets[0].Type != event.ResourceRDSInstance {
		t.Fatalf("unexpected targets: %+v", p.Targets)
	}
	if p.Caller != "deploy-bot" {
		t.Fatalf("caller = %q", p.Caller)
	}
}

func TestParseMalformed(t *testing.T) {
	if _, err := event.Parse("{not json"); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	if _, err := event.Parse(`{"detail":{"eventName":"RunInstances","awsRegion":"us-east-1"}}`); err == nil {
		t.Fatal("expected error for missing identity")
	}
}

func TestParseUnsupported(t *testing.T) {
	body := `{"detail":{"eventID":"e1","eventName":"StartInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","accountId":"111111111111","userName":"bob"}}}`
	if _, err := event.Parse(body); err == nil {
		t.Fatal("expected error for unsupported event")
	}
}

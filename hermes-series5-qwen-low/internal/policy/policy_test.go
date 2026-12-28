package policy

import (
	"os"
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/events"
)

func testCfg() config.Config {
	return config.Config{
		DryRun:         true,
		MaxConcurrency: 5,
		AccountEnv: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		Roles: map[string]config.RoleConfig{
			"111111111111": {RoleName: "OrganizationAccountAccessRole"},
		},
		RequiredTags:   []string{"managedby", "createdby"},
		ManagedByValue: "tag-compliance",
		RetryAttempts:  3,
	}
}

func sampleEvent(t *testing.T) *events.CreateEvent {
	t.Helper()
	body, err := os.ReadFile("../../testdata/runinstances.json")
	if err != nil {
		t.Fatal(err)
	}
	ev, err := events.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestEvaluateAppliesMissingRequiredTags(t *testing.T) {
	ev := sampleEvent(t)
	d, err := Evaluate(testCfg(), ev, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Reason != "non-compliant" {
		t.Fatalf("reason = %q", d.Reason)
	}
	if d.Apply["environment"] != "dev" {
		t.Errorf("environment = %q", d.Apply["environment"])
	}
	if d.Apply["createdby"] != "OrganizationAccountAccessRole/ci-deploy" {
		t.Errorf("createdby = %q", d.Apply["createdby"])
	}
	// managedby was requested at creation time: preserved from request.
	if d.Apply["managedby"] != "team-platform" {
		t.Errorf("managedby = %q", d.Apply["managedby"])
	}
	if len(d.Conflicts) != 0 {
		t.Errorf("unexpected conflicts: %v", d.Conflicts)
	}
}

func TestEvaluateDefaultsManagedBy(t *testing.T) {
	ev := sampleEvent(t)
	ev.RequestedBy = nil // no managedby at creation time
	d, err := Evaluate(testCfg(), ev, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Apply["managedby"] != "tag-compliance" {
		t.Errorf("managedby = %q, want configured default", d.Apply["managedby"])
	}
}

func TestEvaluateCompliantIsNoOp(t *testing.T) {
	ev := sampleEvent(t)
	existing := map[string]string{
		"environment": "dev",
		"createdby":   "OrganizationAccountAccessRole/ci-deploy",
		"managedby":   "team-platform",
		"Name":        "web-tier", // arbitrary existing tag must be preserved
		"team":        "platform",
	}
	d, err := Evaluate(testCfg(), ev, existing)
	if err != nil {
		t.Fatal(err)
	}
	if d.Reason != "compliant" || len(d.Apply) != 0 || len(d.Conflicts) != 0 {
		t.Fatalf("expected no-op, got %+v", d)
	}
}

func TestEvaluateReportsConflictsWithoutOverwrite(t *testing.T) {
	ev := sampleEvent(t)
	existing := map[string]string{
		"environment": "prod", // disagrees with mapping for 111111111111 (dev)
		"createdby":   "user/someoneelse",
		"managedby":   "team-platform", // already compliant; must not appear in Apply
	}
	d, err := Evaluate(testCfg(), ev, existing)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Apply) != 0 {
		t.Errorf("conflicting keys must not be applied: %v", d.Apply)
	}
	if len(d.Conflicts) != 2 {
		t.Fatalf("expected 2 conflicts, got %v", d.Conflicts)
	}
	for _, c := range d.Conflicts {
		if c.Key != "environment" && c.Key != "createdby" {
			t.Errorf("unexpected conflict key %q", c.Key)
		}
	}
}

func TestEvaluateUnmappedAccountFailsClosed(t *testing.T) {
	ev := sampleEvent(t)
	ev.AccountID = "999999999999"
	if _, err := Evaluate(testCfg(), ev, map[string]string{}); err == nil {
		t.Fatal("expected error for unmapped account")
	}
}

func TestEvaluateEnvironmentEnforcedWhenNotRequiredTag(t *testing.T) {
	cfg := testCfg()
	cfg.RequiredTags = []string{"managedby", "createdby"} // environment not listed
	ev := sampleEvent(t)
	d, err := Evaluate(cfg, ev, map[string]string{"managedby": "team-platform"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Apply["environment"] != "dev" {
		t.Errorf("environment should still be enforced: %v", d.Apply)
	}
}

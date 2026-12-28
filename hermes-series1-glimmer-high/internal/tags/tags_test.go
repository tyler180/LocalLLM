package tags

import (
	"testing"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/event"
)

func testConfig() *config.Config {
	return &config.Config{
		DryRun:         true,
		ManagedBy:      "tag-compliance",
		AccountEnv:     map[string]string{"111122223333": "dev", "444455556666": "qa"},
		Allowed:        map[string]bool{"111122223333": true, "444455556666": true},
		LocalAccount:   "111122223333",
		MaxConcurrency: 5,
	}
}

func TestDesiredFromMappingAndCaller(t *testing.T) {
	ev := &event.ParsedEvent{
		SourceAccount: "444455556666",
		UserIdentity:  event.UserIdentity{Type: "IAMUser", UserName: "bob"},
	}
	got, err := Desired(testConfig(), ev)
	if err != nil {
		t.Fatalf("Desired: %v", err)
	}
	want := map[string]string{"environment": "qa", "managedby": "tag-compliance", "createdby": "bob"}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("desired[%s]=%q want %q (full %v)", k, got[k], v, got)
		}
	}
}

func TestDesiredUnmappedAccount(t *testing.T) {
	ev := &event.ParsedEvent{SourceAccount: "999988887777", UserIdentity: event.UserIdentity{Type: "IAMUser", UserName: "x"}}
	if _, err := Desired(testConfig(), ev); err == nil {
		t.Fatal("expected error for unmapped account")
	}
}

func TestPlanPreservesExistingAndReportsConflict(t *testing.T) {
	existing := map[string]string{
		"environment": "prod", // conflicts with desired dev
		"managedby":   "tag-compliance",
		"custom":      "keep-me",
	}
	desired := map[string]string{"environment": "dev", "managedby": "tag-compliance", "createdby": "alice"}
	toApply, conflicts := Plan(existing, desired)
	if len(conflicts) != 1 || conflicts[0].Key != "environment" {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	if _, ok := toApply["environment"]; ok {
		t.Fatal("conflicting environment must be preserved, not overwritten")
	}
	if toApply["createdby"] != "alice" {
		t.Fatalf("missing createdby should be applied, got %v", toApply)
	}
	if _, ok := toApply["managedby"]; ok {
		t.Fatal("already-correct managedby must not be re-applied")
	}
}

func TestPlanAllPresentNoApply(t *testing.T) {
	existing := map[string]string{"environment": "dev", "managedby": "tag-compliance", "createdby": "alice"}
	toApply, conflicts := Plan(existing, existing)
	if len(toApply) != 0 || len(conflicts) != 0 {
		t.Fatalf("expected no-op, got apply=%v conflicts=%v", toApply, conflicts)
	}
}

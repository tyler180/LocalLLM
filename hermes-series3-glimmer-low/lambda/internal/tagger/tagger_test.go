package tagger

import "testing"

func TestPlanPreservesAndReportsConflicts(t *testing.T) {
	apply, conflicts := Plan(
		map[string]string{"environment": "prod", "managedby": "other", "custom": "x"},
		map[string]string{"environment": "dev", "managedby": "tag-compliance", "createdby": "alice"},
	)
	if apply["environment"] != "" || apply["managedby"] != "" {
		t.Fatalf("existing tags must be preserved, apply=%v", apply)
	}
	if apply["createdby"] != "alice" {
		t.Fatalf("missing createdby should be applied: %v", apply)
	}
	if len(conflicts) != 2 {
		t.Fatalf("want 2 conflicts, got %+v", conflicts)
	}
}

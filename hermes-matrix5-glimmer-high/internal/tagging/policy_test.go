package tagging

import "testing"

func TestEvaluateAddsMissingAndPreservesExisting(t *testing.T) {
	existing := map[string]string{
		"Name":        "web",
		"environment": "dev",
	}
	desired := DesiredTags("dev", "platform-team", "alice")
	d := Evaluate(existing, desired)
	if d.AlreadyCompliant {
		t.Fatal("should not be compliant when managedby/createdby missing")
	}
	if d.ToApply["environment"] != "" {
		t.Fatalf("existing valid environment must not be re-applied: %v", d.ToApply)
	}
	if d.ToApply["managedby"] != "platform-team" || d.ToApply["createdby"] != "alice" {
		t.Fatalf("ToApply = %v", d.ToApply)
	}
	if len(d.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %v", d.Conflicts)
	}
}

func TestEvaluateConflictPreservesExisting(t *testing.T) {
	existing := map[string]string{"environment": "qa", "managedby": "platform-team", "createdby": "alice"}
	desired := DesiredTags("dev", "platform-team", "alice")
	d := Evaluate(existing, desired)
	if len(d.Conflicts) != 1 || d.Conflicts[0].Key != "environment" {
		t.Fatalf("conflicts = %v", d.Conflicts)
	}
	if len(d.ToApply) != 0 {
		t.Fatalf("conflicting key must not be applied, ToApply=%v", d.ToApply)
	}
	if d.AlreadyCompliant {
		t.Fatal("conflict means not compliant")
	}
}

func TestEvaluateFullyCompliant(t *testing.T) {
	desired := DesiredTags("prod", "platform-team", "carol")
	d := Evaluate(desired, desired)
	if !d.AlreadyCompliant || len(d.ToApply) != 0 || len(d.Conflicts) != 0 {
		t.Fatalf("decision = %+v", d)
	}
}

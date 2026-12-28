package tags

import "testing"

func TestDecidePreservesExistingAndReportsConflicts(t *testing.T) {
	desired := Desired{Environment: "dev", ManagedBy: "tag-compliance", CreatedBy: "alice"}
	existing := map[string]string{
		"environment": "prod", // conflict: desired wins only if missing; existing preserved
		"managedby":   "tag-compliance",
		"team":        "payments", // non-managed: untouched by Decide
		// createdby missing -> applied
	}
	dec := Decide(desired, existing)
	if len(dec.ToApply) != 1 || dec.ToApply["createdby"] != "alice" {
		t.Fatalf("ToApply = %v, want only createdby=alice", dec.ToApply)
	}
	if len(dec.Conflicts) != 1 {
		t.Fatalf("Conflicts = %v, want one environment conflict", dec.Conflicts)
	}
	if dec.UpToDate {
		t.Fatal("UpToDate true despite conflict/missing")
	}
}

func TestDecideUpToDate(t *testing.T) {
	d := Desired{Environment: "qa", ManagedBy: "tag-compliance", CreatedBy: "bob"}
	dec := Decide(d, d.Values())
	if !dec.UpToDate || len(dec.ToApply) != 0 || len(dec.Conflicts) != 0 {
		t.Fatalf("dec = %+v", dec)
	}
}

func TestValidateDesired(t *testing.T) {
	if err := ValidateDesired(Desired{Environment: "dev", ManagedBy: "x", CreatedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []Desired{
		{Environment: "", ManagedBy: "x", CreatedBy: "alice"},
		{Environment: "staging", ManagedBy: "x", CreatedBy: "alice"},
		{Environment: "dev", ManagedBy: "", CreatedBy: "alice"},
		{Environment: "dev", ManagedBy: "x", CreatedBy: ""},
	} {
		if err := ValidateDesired(d); err == nil {
			t.Fatalf("invalid desired accepted: %+v", d)
		}
	}
}

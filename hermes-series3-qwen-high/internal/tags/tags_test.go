package tags

import "testing"

func TestDesired(t *testing.T) {
	got := Desired("prod", "platform-team", "arn:aws:iam::111111111111:role/DeployRole")
	want := map[string]string{
		"environment": "prod",
		"managedby":   "platform-team",
		"createdby":   "arn:aws:iam::111111111111:role/DeployRole",
	}
	if len(got) != 3 {
		t.Fatalf("len = %d", len(got))
	}
	for _, tag := range got {
		if want[tag.Key] != tag.Value {
			t.Errorf("tag %s = %q, want %q", tag.Key, tag.Value, want[tag.Key])
		}
	}
}

func TestDiffAddsMissing(t *testing.T) {
	desired := Desired("dev", "platform-team", "caller-arn")
	plan := Diff(desired, nil)
	if len(plan.Add) != 3 {
		t.Fatalf("Add = %v, want 3 tags", plan.Add)
	}
	if len(plan.Conflicts) != 0 {
		t.Errorf("Conflicts = %v, want none", plan.Conflicts)
	}
	if plan.IsCompliant() {
		t.Error("IsCompliant = true with empty existing tags")
	}
}

func TestDiffPreservesMatching(t *testing.T) {
	desired := Desired("qa", "platform-team", "caller-arn")
	existing := []Tag{
		{Key: "environment", Value: "qa"},
		{Key: "managedby", Value: "platform-team"},
		{Key: "createdby", Value: "caller-arn"},
	}
	plan := Diff(desired, existing)
	if len(plan.Add) != 0 {
		t.Errorf("Add = %v, want none", plan.Add)
	}
	if plan.HasConflicts() {
		t.Errorf("Conflicts = %v, want none", plan.Conflicts)
	}
	if !plan.IsCompliant() {
		t.Error("IsCompliant = false")
	}
	if len(plan.Preserve) != 3 {
		t.Errorf("Preserve = %v", plan.Preserve)
	}
}

func TestDiffReportsConflictNeverOverwrites(t *testing.T) {
	desired := Desired("prod", "platform-team", "caller-arn")
	existing := []Tag{
		{Key: "environment", Value: "dev"}, // conflicts with prod
		{Key: "owner", Value: "alice"},     // unrelated, preserved
	}
	plan := Diff(desired, existing)

	if len(plan.Conflicts) != 1 {
		t.Fatalf("Conflicts = %v, want exactly 1", plan.Conflicts)
	}
	c := plan.Conflicts[0]
	if c.Key != "environment" || c.Existing != "dev" || c.Desired != "prod" {
		t.Errorf("Conflict = %+v", c)
	}
	// environment must NOT be in Add (never overwrite existing tags).
	for _, a := range plan.Add {
		if a.Key == "environment" {
			t.Error("environment must not be added over an existing conflicting tag")
		}
	}
	// managedby and createdby are missing and must be added.
	addKeys := map[string]bool{}
	for _, a := range plan.Add {
		addKeys[a.Key] = true
	}
	if !addKeys["managedby"] || !addKeys["createdby"] {
		t.Errorf("Add = %v, want managedby+createdby", plan.Add)
	}
	// Unrelated tag preserved.
	found := false
	for _, p := range plan.Preserve {
		if p == "owner" {
			found = true
		}
	}
	if !found {
		t.Errorf("Preserve = %v, want owner", plan.Preserve)
	}
	if plan.HasConflicts() != true {
		t.Error("HasConflicts = false")
	}
}

func TestDiffIdempotent(t *testing.T) {
	desired := Desired("dev", "platform-team", "caller-arn")
	// Applying twice: second diff over the result of the first must be empty.
	existing := []Tag{}
	first := Diff(desired, existing)
	for _, a := range first.Add {
		existing = append(existing, a)
	}
	second := Diff(desired, existing)
	if len(second.Add) != 0 || second.HasConflicts() {
		t.Errorf("second diff = add:%v conflicts:%v, want empty", second.Add, second.Conflicts)
	}
}

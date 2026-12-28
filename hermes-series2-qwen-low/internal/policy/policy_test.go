package policy

import "testing"

func TestDesiredTagsRequiresAccountMapping(t *testing.T) {
	p := &Policy{
		AccountEnvMap: map[string]string{"111111111111": "prod"},
		ManagedBy:     "platform-team",
	}
	tags, err := p.DesiredTags("999999999999", "iam-user:x")
	if err == nil {
		t.Fatalf("expected error for unmapped account, got tags %v", tags)
	}
	tags, err = p.DesiredTags("111111111111", "assumed-role:R/S")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		"environment": "prod",
		"managedby":   "platform-team",
		"createdby":   "assumed-role:R/S",
	}
	for k, v := range want {
		if tags[k] != v {
			t.Errorf("tags[%q] = %q, want %q", k, tags[k], v)
		}
	}
}

func TestDesiredTagsRequiresManagedBy(t *testing.T) {
	p := &Policy{AccountEnvMap: map[string]string{"1": "dev"}}
	if _, err := p.DesiredTags("1", "x"); err == nil {
		t.Fatal("expected error when managedby is empty")
	}
}

func TestMergeAddsMissingAndPreservesExisting(t *testing.T) {
	existing := map[string]string{"Name": "web", "team": "infra"}
	desired := map[string]string{
		"environment": "dev",
		"managedby":   "platform",
		"createdby":   "iam-user:ci",
	}
	plan := Merge("i-1", existing, desired)
	if len(plan.Add) != 3 {
		t.Errorf("Add = %v, want 3 entries", plan.Add)
	}
	if plan.Preserve["Name"] != "web" || plan.Preserve["team"] != "infra" {
		t.Errorf("Preserve = %v", plan.Preserve)
	}
	if len(plan.Conflicts) != 0 {
		t.Errorf("Conflicts = %v, want none", plan.Conflicts)
	}
	if !plan.NeedsWrite() {
		t.Error("NeedsWrite = false, want true")
	}
}

func TestMergeReportsConflictAndPreservesExisting(t *testing.T) {
	existing := map[string]string{"environment": "qa"}
	desired := map[string]string{
		"environment": "prod",
		"managedby":   "platform",
		"createdby":   "iam-user:ci",
	}
	plan := Merge("vol-1", existing, desired)
	if len(plan.Conflicts) != 1 {
		t.Fatalf("Conflicts = %v, want exactly 1", plan.Conflicts)
	}
	c := plan.Conflicts[0]
	if c.Key != "environment" || c.Existing != "qa" || c.Desired != "prod" {
		t.Errorf("conflict = %+v", c)
	}
	if _, added := plan.Add["environment"]; added {
		t.Error("conflicting key must not be overwritten via Add")
	}
	if plan.Preserve["environment"] != "qa" {
		t.Error("existing value must be preserved")
	}
	if len(plan.Add) != 2 {
		t.Errorf("Add = %v, want managedby+createdby only", plan.Add)
	}
}

func TestMergeFullyCompliant(t *testing.T) {
	tags := map[string]string{
		"environment": "dev",
		"managedby":   "platform",
		"createdby":   "iam-user:ci",
		"Name":        "db",
	}
	plan := Merge("db-1", tags, map[string]string{
		"environment": "dev",
		"managedby":   "platform",
		"createdby":   "iam-user:ci",
	})
	if plan.NeedsWrite() {
		t.Errorf("NeedsWrite = true, want false; Add=%v", plan.Add)
	}
	if len(plan.Conflicts) != 0 {
		t.Errorf("Conflicts = %v", plan.Conflicts)
	}
	if len(plan.Preserve) != 4 {
		t.Errorf("Preserve = %v, want all 4 tags", plan.Preserve)
	}
}

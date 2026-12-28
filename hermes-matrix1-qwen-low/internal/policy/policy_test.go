package policy

import "testing"

func TestEvaluateAddsMissingTags(t *testing.T) {
	p := Evaluate(Input{
		ExistingTags:    map[string]string{"managedby": "platform-team", "Name": "web"},
		CreatedBy:       "assumed-role/PlatformAdmin/session-1",
		Environment:     "dev",
		RequiredTagKeys: []string{"managedby", "createdby"},
	})
	if p.HasViolations() {
		t.Fatalf("unexpected violations: %v", p.Violations)
	}
	if p.Add["environment"] != "dev" {
		t.Errorf("environment = %q", p.Add["environment"])
	}
	if p.Add["createdby"] != "assumed-role/PlatformAdmin/session-1" {
		t.Errorf("createdby = %q", p.Add["createdby"])
	}
	if _, ok := p.Add["managedby"]; ok {
		t.Error("managedby already present and valid; must not be re-added")
	}
	if len(p.Conflicts) != 0 {
		t.Errorf("unexpected conflicts: %v", p.Conflicts)
	}
}

func TestEvaluateReportsConflictWithoutOverwrite(t *testing.T) {
	p := Evaluate(Input{
		ExistingTags:    map[string]string{"managedby": "other-team", "environment": "qa"},
		CreatedBy:       "iam-user/tyler",
		Environment:     "dev",
		RequiredTagKeys: []string{"managedby", "createdby"},
	})
	// environment exists with a different value -> conflict, preserved.
	// managedby exists; nothing derives a different value for it, so it is
	// simply preserved (no conflict).
	if len(p.Conflicts) != 1 || p.Conflicts[0].Key != "environment" {
		t.Fatalf("want 1 environment conflict, got %v", p.Conflicts)
	}
	for _, c := range p.Conflicts {
		if _, adding := p.Add[c.Key]; adding {
			t.Errorf("conflicting key %q must not be overwritten", c.Key)
		}
	}
	if _, ok := p.Add["managedby"]; ok {
		t.Error("existing managedby must be preserved, not re-added")
	}
	if p.HasViolations() {
		t.Errorf("unexpected violations: %v", p.Violations)
	}
}

func TestEvaluateMissingManagedByIsViolation(t *testing.T) {
	p := Evaluate(Input{
		ExistingTags:    map[string]string{},
		CreatedBy:       "iam-user/tyler",
		Environment:     "dev",
		RequiredTagKeys: []string{"managedby", "createdby"},
	})
	if !p.HasViolations() {
		t.Fatal("missing managedby must be a violation")
	}
}

func TestEvaluateASGManagedSkipped(t *testing.T) {
	p := Evaluate(Input{
		ASGManaged:      true,
		Environment:     "dev",
		CreatedBy:       "x",
		RequiredTagKeys: []string{"managedby"},
	})
	if !p.Skipped {
		t.Fatal("ASG-managed resource must be skipped")
	}
	if p.SkipReason == "" {
		t.Error("skip reason required")
	}
}

func TestEvaluateUnmappedAccountSkipped(t *testing.T) {
	p := Evaluate(Input{
		Environment:     "",
		CreatedBy:       "x",
		RequiredTagKeys: []string{"managedby"},
	})
	if !p.Skipped {
		t.Fatal("unmapped account must be skipped, not failed")
	}
}

func TestEvaluateAlreadyCompliant(t *testing.T) {
	p := Evaluate(Input{
		ExistingTags: map[string]string{
			"managedby":   "platform-team",
			"createdby":   "assumed-role/A/s",
			"environment": "prod",
		},
		CreatedBy:       "assumed-role/A/s",
		Environment:     "prod",
		RequiredTagKeys: []string{"managedby", "createdby"},
	})
	if len(p.Add) != 0 {
		t.Errorf("nothing to add, got %v", p.Add)
	}
	if len(p.Conflicts) != 0 || p.HasViolations() {
		t.Errorf("unexpected conflicts/violations: %v %v", p.Conflicts, p.Violations)
	}
}

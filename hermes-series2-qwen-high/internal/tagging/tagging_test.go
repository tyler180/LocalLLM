package tagging

import (
	"reflect"
	"sort"
	"testing"
)

func TestPlanAddsMissingKeys(t *testing.T) {
	desired := map[string]string{"environment": "dev", "managedby": "pipeline", "createdby": "assumed-role/Deployer"}
	existing := map[string]string{"Name": "web-1"}

	r := Plan("i-1", desired, existing)

	wantAdd := map[string]string{"environment": "dev", "managedby": "pipeline", "createdby": "assumed-role/Deployer"}
	if !reflect.DeepEqual(r.Add, wantAdd) {
		t.Errorf("Add = %v, want %v", r.Add, wantAdd)
	}
	if len(r.Conflicts) != 0 {
		t.Errorf("unexpected conflicts: %v", r.Conflicts)
	}
	if len(r.Compliant) != 0 {
		t.Errorf("unexpected compliant: %v", r.Compliant)
	}
	if r.ResourceID != "i-1" {
		t.Errorf("ResourceID = %q", r.ResourceID)
	}
}

func TestPlanNeverModifiesExistingTags(t *testing.T) {
	desired := map[string]string{"environment": "prod"}
	existing := map[string]string{
		"environment": "dev", // user-set value; must win
		"Name":        "keep-me",
	}

	r := Plan("i-2", desired, existing)

	if len(r.Add) != 0 {
		t.Errorf("conflicting key must not be added: %v", r.Add)
	}
	if len(r.Conflicts) != 1 {
		t.Fatalf("Conflicts = %v, want exactly 1", r.Conflicts)
	}
	c := r.Conflicts[0]
	if c.Key != "environment" || c.Existing != "dev" || c.Desired != "prod" || c.ResourceID != "i-2" {
		t.Errorf("conflict = %+v", c)
	}
	// The existing map must be untouched.
	if existing["environment"] != "dev" || existing["Name"] != "keep-me" {
		t.Errorf("existing map mutated: %v", existing)
	}
}

func TestPlanCompliantKeys(t *testing.T) {
	desired := map[string]string{"environment": "qa", "managedby": "pipeline"}
	existing := map[string]string{"environment": "qa", "Name": "x"}

	r := Plan("vol-1", desired, existing)

	if len(r.Add) != 1 || r.Add["managedby"] != "pipeline" {
		t.Errorf("Add = %v", r.Add)
	}
	if len(r.Compliant) != 1 || r.Compliant["environment"] != "qa" {
		t.Errorf("Compliant = %v", r.Compliant)
	}
	if len(r.Conflicts) != 0 {
		t.Errorf("Conflicts = %v", r.Conflicts)
	}
}

func TestPlanIgnoresEmptyDesiredValues(t *testing.T) {
	desired := map[string]string{"environment": "", "managedby": "pipeline"}
	r := Plan("i-3", desired, nil)

	if _, ok := r.Add["environment"]; ok {
		t.Error("empty desired value must never be enforced")
	}
	if r.Add["managedby"] != "pipeline" {
		t.Errorf("Add = %v", r.Add)
	}
}

func TestPlanFullyCompliant(t *testing.T) {
	desired := map[string]string{"environment": "prod", "managedby": "pipeline", "createdby": "iam-user/bob"}
	existing := map[string]string{
		"environment": "prod",
		"managedby":   "pipeline",
		"createdby":   "iam-user/bob",
		"Name":        "untouched",
	}

	r := Plan("i-4", desired, existing)

	if len(r.Add) != 0 || len(r.Conflicts) != 0 || len(r.Compliant) != 3 {
		t.Errorf("Add=%v Conflicts=%v Compliant=%v", r.Add, r.Conflicts, r.Compliant)
	}
}

func TestIsASGManaged(t *testing.T) {
	if IsASGManaged(map[string]string{"aws:autoscaling:groupName": "my-asg"}) != true {
		t.Error("ASG-managed tag must be detected")
	}
	if IsASGManaged(map[string]string{"Name": "web"}) != false {
		t.Error("unmanaged resource must not be detected")
	}
	if IsASGManaged(nil) != false {
		t.Error("nil tags must not be detected")
	}
}

func TestPlanDeterministicConflictOrder(t *testing.T) {
	desired := map[string]string{"a": "1", "b": "2", "c": "3"}
	existing := map[string]string{"a": "x", "b": "y", "c": "z"}

	r := Plan("i-5", desired, existing)
	keys := make([]string, 0, len(r.Conflicts))
	for _, c := range r.Conflicts {
		keys = append(keys, c.Key)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"a", "b", "c"}) {
		t.Errorf("conflict keys = %v", keys)
	}
}

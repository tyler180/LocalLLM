package policy

import (
	"os"
	"path/filepath"
	"testing"

	"tagcompliance/internal/events"
)

func readFile(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("..", "..", "fixtures", name))
}

func newEvaluator() Evaluator {
	return Evaluator{
		AccountEnv: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		RequiredTags:     []string{"environment", "managedby", "createdby"},
		ManagedByDefault: "unassigned",
		AllowedRoleARNs: []string{
			"arn:aws:sts::111111111111:assumed-role/PlatformDeployRole/deploy-session",
			"arn:aws:sts::333333333333:assumed-role/OrgAccountAccess/admin",
		},
	}
}

func parseFixture(t *testing.T, name string) *events.CloudTrailEvent {
	t.Helper()
	data, err := readFile(name)
	if err != nil {
		t.Fatal(err)
	}
	evt, err := events.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return evt
}

func TestEvaluateMultiInstanceRemediate(t *testing.T) {
	evt := parseFixture(t, "runinstances_multi.json")
	results := newEvaluator().Evaluate(evt)
	if len(results) != 2 {
		t.Fatalf("want 2 results, got %d", len(results))
	}
	for _, r := range results {
		d := r.Decision
		if d.Status != StatusRemediate {
			t.Errorf("%s: status = %s, want remediate", d.ResourceID, d.Status)
		}
		// managedby present at creation -> preserved; environment + createdby missing.
		wantMissing := []string{"createdby", "environment"}
		if !equal(d.Missing, wantMissing) {
			t.Errorf("%s: missing = %v, want %v", d.ResourceID, d.Missing, wantMissing)
		}
		if d.Enforced["managedby"] != "platform-team" {
			t.Errorf("%s: managedby not preserved: %v", d.ResourceID, d.Enforced)
		}
		if d.Enforced["environment"] != "dev" {
			t.Errorf("%s: environment = %q", d.ResourceID, d.Enforced["environment"])
		}
		if d.CreatedBy == "" {
			t.Errorf("%s: createdby empty", d.ResourceID)
		}
	}
}

func TestEvaluateASGSkipped(t *testing.T) {
	evt := parseFixture(t, "runinstances_asg.json")
	results := newEvaluator().Evaluate(evt)
	if len(results) != 1 || results[0].Decision.Status != StatusSkipped {
		t.Fatalf("results = %+v", results)
	}
}

func TestEvaluateConflictReportedNotOverwritten(t *testing.T) {
	evt := parseFixture(t, "createdbinstance_conflict.json")
	results := newEvaluator().Evaluate(evt)
	if len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	d := results[0].Decision
	if d.Status != StatusConflict {
		t.Fatalf("status = %s, want conflict", d.Status)
	}
	// environment=staging exists but prod account expects prod.
	found := false
	for _, c := range d.Conflicts {
		if c == "environment=staging!=prod" {
			found = true
		}
	}
	if !found {
		t.Errorf("conflicts = %v", d.Conflicts)
	}
	// createdby missing is tracked alongside the conflict.
	if len(d.Missing) == 0 || d.Missing[0] != "createdby" {
		t.Errorf("missing = %v", d.Missing)
	}
}

func TestEvaluateCompliant(t *testing.T) {
	evt := parseFixture(t, "runinstances_compliant.json")
	results := newEvaluator().Evaluate(evt)
	if len(results) != 1 || results[0].Decision.Status != StatusCompliant {
		t.Fatalf("results = %+v", results)
	}
}

func TestEvaluateUnmappedAccountSkipped(t *testing.T) {
	evt := parseFixture(t, "unmapped_account.json")
	results := newEvaluator().Evaluate(evt)
	if len(results) != 1 || results[0].Decision.Status != StatusSkipped {
		t.Fatalf("results = %+v", results)
	}
}

func TestEvaluateFailedCallSkipped(t *testing.T) {
	evt := parseFixture(t, "failed_call.json")
	results := newEvaluator().Evaluate(evt)
	if len(results) != 1 || results[0].Decision.Status != StatusSkipped {
		t.Fatalf("results = %+v", results)
	}
}

func TestEvaluateNotAllowlistedRoleSkipped(t *testing.T) {
	evt := parseFixture(t, "runinstances_asg.json")
	// Neutralize ASG detection by clearing userAgent + ASG tag, then use an
	// unlisted role.
	evt.UserAgent = "curl/8.0"
	ev := newEvaluator()
	ev.AllowedRoleARNs = []string{"arn:aws:sts::111111111111:assumed-role/SomeOtherRole/x"}
	results := ev.Evaluate(evt)
	if len(results) != 1 || results[0].Decision.Status != StatusSkipped {
		t.Fatalf("results = %+v", results)
	}
}

func TestEvaluateManagedByDefaultWhenMissing(t *testing.T) {
	evt := parseFixture(t, "createvolume_notags.json")
	results := newEvaluator().Evaluate(evt)
	d := results[0].Decision
	if d.Status != StatusRemediate {
		t.Fatalf("status = %s", d.Status)
	}
	if d.Enforced["managedby"] != "unassigned" {
		t.Errorf("managedby default not applied: %v", d.Enforced)
	}
}

func TestEvaluateManagedByViolationWithoutDefault(t *testing.T) {
	evt := parseFixture(t, "createvolume_notags.json")
	ev := newEvaluator()
	ev.ManagedByDefault = ""
	results := ev.Evaluate(evt)
	d := results[0].Decision
	if _, ok := d.Enforced["managedby"]; ok {
		t.Errorf("managedby should not be enforced without default: %v", d.Enforced)
	}
	// managedby stays missing -> remediate for the other two tags.
	if d.Status != StatusRemediate {
		t.Errorf("status = %s", d.Status)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

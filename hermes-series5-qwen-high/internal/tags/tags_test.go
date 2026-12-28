package tags

import "testing"

func TestEvaluateAppliesMissingTags(t *testing.T) {
	plan := Evaluate(PlanOptions{
		Desired:  map[string]string{"managedby": "platform", "createdby": "arn:aws:sts::1:assumed-role/R/s"},
		Required: []string{"managedby", "createdby"},
		Existing: []Tag{{Key: "Name", Value: "web"}},
	})
	if plan.Action != ActionApply {
		t.Fatalf("action = %q, want apply", plan.Action)
	}
	if len(plan.Add) != 2 {
		t.Fatalf("expected 2 added tags, got %v", plan.Add)
	}
	// Existing tags are preserved: only missing keys appear in Add.
	for _, tg := range plan.Add {
		if tg.Key == "Name" {
			t.Errorf("existing tag Name must not be in Add: %v", plan.Add)
		}
	}
}

func TestEvaluateCompliantIsNoop(t *testing.T) {
	plan := Evaluate(PlanOptions{
		Desired:  map[string]string{"managedby": "platform", "createdby": "caller"},
		Required: []string{"managedby", "createdby"},
		Existing: []Tag{
			{Key: "Name", Value: "web"},
			{Key: "managedby", Value: "platform"},
			{Key: "createdby", Value: "caller"},
		},
	})
	if plan.Action != ActionSkipCompliant {
		t.Fatalf("action = %q, want skip_compliant", plan.Action)
	}
	if len(plan.Add) != 0 {
		t.Errorf("compliant resource must not add tags: %v", plan.Add)
	}
}

func TestEvaluateConflictReportedNotOverwritten(t *testing.T) {
	plan := Evaluate(PlanOptions{
		Desired:  map[string]string{"managedby": "platform", "createdby": "caller"},
		Required: []string{"managedby", "createdby"},
		Existing: []Tag{{Key: "managedby", Value: "someone-else"}},
	})
	if plan.Action != ActionSkipConflict {
		t.Fatalf("action = %q, want skip_conflict", plan.Action)
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Key != "managedby" ||
		plan.Conflicts[0].Existing != "someone-else" || plan.Conflicts[0].Desired != "platform" {
		t.Fatalf("unexpected conflicts: %+v", plan.Conflicts)
	}
	// Never overwrite: conflicting key must not be in Add, and the missing
	// createdby is also not applied because the conflict wins.
	for _, tg := range plan.Add {
		if tg.Key == "managedby" {
			t.Errorf("conflicting tag must not be re-applied: %v", plan.Add)
		}
	}
}

func TestEvaluateASGManagedSkipped(t *testing.T) {
	plan := Evaluate(PlanOptions{
		Desired:    map[string]string{"managedby": "platform"},
		Required:   []string{"managedby"},
		Existing:   []Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}},
		ASGManaged: IsASGManaged([]Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}}),
	})
	if plan.Action != ActionSkipASG {
		t.Fatalf("action = %q, want skip_asg_managed", plan.Action)
	}
	if len(plan.Add) != 0 {
		t.Errorf("ASG-managed resource must not be tagged: %v", plan.Add)
	}
}

func TestIsASGManagedPrefixes(t *testing.T) {
	if !IsASGManaged([]Tag{{Key: "aws:autoscaling:groupName", Value: "x"}}) {
		t.Error("groupName tag should mark ASG-managed")
	}
	if !IsASGManaged([]Tag{{Key: "aws:autoscaling:foo", Value: "x"}}) {
		t.Error("aws:autoscaling: prefix should mark ASG-managed")
	}
	if IsASGManaged([]Tag{{Key: "Name", Value: "x"}, {Key: "managedby", Value: "y"}}) {
		t.Error("ordinary tags must not mark ASG-managed")
	}
}

func TestEvaluateDryRun(t *testing.T) {
	plan := Evaluate(PlanOptions{
		Desired:  map[string]string{"managedby": "platform"},
		Required: []string{"managedby"},
		DryRun:   true,
	})
	if plan.Action != ActionDryRun {
		t.Fatalf("action = %q, want dry_run", plan.Action)
	}
	if len(plan.Add) != 1 {
		t.Fatalf("dry run should still list planned tags: %v", plan.Add)
	}
}

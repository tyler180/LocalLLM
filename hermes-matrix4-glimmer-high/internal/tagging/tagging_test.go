package tagging

import (
	"testing"

	"example.com/tag-compliance/internal/eventparse"
)

func TestPlanTagsAppliesAllWhenMissing(t *testing.T) {
	plan := PlanTags(eventparse.ResourceInstance, map[string]string{}, DesiredTags("dev", "platform-team", "arn:aws:iam::1:user/alice"))
	if len(plan.Apply) != 3 || plan.Apply["environment"] != "dev" {
		t.Fatalf("plan.Apply = %v", plan.Apply)
	}
}

func TestPlanTagsPreservesValidAndReportsConflict(t *testing.T) {
	// Existing environment is a valid value but disagrees with the
	// mapping: preserve it, report a conflict, do not overwrite.
	plan := PlanTags(eventparse.ResourceInstance,
		map[string]string{"environment": "qa", "managedby": "other-team", "createdby": "arn:aws:iam::1:user/alice"},
		DesiredTags("prod", "platform-team", "arn:aws:iam::1:user/bob"))
	if len(plan.Apply) != 0 {
		t.Fatalf("expected no writes, got %v", plan.Apply)
	}
	if len(plan.Conflicts) != 3 {
		t.Fatalf("expected 3 conflicts, got %v", plan.Conflicts)
	}
	if plan.Preserved["environment"] != "qa" {
		t.Fatalf("preserved = %v", plan.Preserved)
	}
}

func TestPlanTagsInvalidExistingEnvironmentIsRewritten(t *testing.T) {
	plan := PlanTags(eventparse.ResourceVolume,
		map[string]string{"environment": "staging"},
		DesiredTags("dev", "platform-team", "caller"))
	if plan.Apply["environment"] != "dev" {
		t.Fatalf("invalid env should be rewritten, got %v", plan.Apply)
	}
}

func TestPlanTagsASGSkip(t *testing.T) {
	plan := PlanTags(eventparse.ResourceInstance,
		map[string]string{"aws:autoscaling:groupName": "asg-1"},
		DesiredTags("dev", "team", "caller"))
	if !plan.ASG {
		t.Fatal("ASG instance must be flagged")
	}
	if len(plan.Apply) != 0 {
		t.Fatalf("ASG plan must not apply tags: %v", plan.Apply)
	}
	// The ASG tag only skips EC2 instances, not volumes.
	if PlanTags(eventparse.ResourceVolume, map[string]string{"aws:autoscaling:groupName": "x"}, DesiredTags("dev", "t", "c")).ASG {
		t.Fatal("volume must not be treated as ASG-managed")
	}
}

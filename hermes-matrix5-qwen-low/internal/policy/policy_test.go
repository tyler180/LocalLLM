package policy

import (
	"testing"

	"tagenforcer/internal/events"
)

func baseInput() Input {
	return Input{
		ResourceID:    "i-0aaa1111bbbb2222",
		Kind:          events.KindEC2Instance,
		AccountID:     "111111111111",
		Region:        "us-east-1",
		CreatedBy:     "assumed-role/TagEnforcerRole/deploy-session",
		EnvironmentBy: map[string]string{"111111111111": "dev"},
		ExistingTags:  map[string]string{},
	}
}

func TestEvaluateAddsRequiredTags(t *testing.T) {
	plan, err := Evaluate(baseInput())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if plan.Skipped {
		t.Fatal("unexpected skip")
	}
	got := map[string]string{}
	for _, tag := range plan.TagsToAdd {
		got[tag.Key] = tag.Value
	}
	if got["environment"] != "dev" {
		t.Fatalf("environment = %q", got["environment"])
	}
	if got["createdby"] != "assumed-role/TagEnforcerRole/deploy-session" {
		t.Fatalf("createdby = %q", got["createdby"])
	}
	if got["managedby"] != "platform-tagging" {
		t.Fatalf("managedby = %q", got["managedby"])
	}
	if len(plan.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", plan.Conflicts)
	}
}

func TestEvaluatePreservesExistingValidTags(t *testing.T) {
	in := baseInput()
	in.ExistingTags = map[string]string{
		"managedby":   "team-infra",
		"Name":        "web",
		"environment": "dev",
	}
	plan, err := Evaluate(in)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	got := map[string]string{}
	for _, tag := range plan.TagsToAdd {
		got[tag.Key] = tag.Value
	}
	if _, ok := got["managedby"]; ok {
		t.Fatal("existing managedby must be preserved, not re-added")
	}
	if got["createdby"] == "" {
		t.Fatal("createdby should still be added")
	}
	if len(plan.Conflicts) != 0 {
		t.Fatalf("valid existing tags must not conflict: %+v", plan.Conflicts)
	}
}

func TestEvaluateReportsConflictsWithoutOverwrite(t *testing.T) {
	in := baseInput()
	in.ExistingTags = map[string]string{
		"createdby":   "user/someone-else",
		"environment": "prod", // account maps to dev
	}
	plan, err := Evaluate(in)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(plan.Conflicts) != 2 {
		t.Fatalf("expected 2 conflicts, got %+v", plan.Conflicts)
	}
	got := map[string]string{}
	for _, tag := range plan.TagsToAdd {
		got[tag.Key] = tag.Value
	}
	if _, ok := got["createdby"]; ok {
		t.Fatal("must not overwrite existing createdby")
	}
	if _, ok := got["environment"]; ok {
		t.Fatal("must not overwrite existing environment")
	}
}

func TestEvaluateEmptyRequiredTagIsConflict(t *testing.T) {
	in := baseInput()
	in.ExistingTags = map[string]string{"managedby": ""}
	plan, err := Evaluate(in)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	found := false
	for _, c := range plan.Conflicts {
		if c.Key == "managedby" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected managedby empty-value conflict: %+v", plan.Conflicts)
	}
}

func TestEvaluateUnmappedAccountIsError(t *testing.T) {
	in := baseInput()
	in.AccountID = "999999999999"
	if _, err := Evaluate(in); err == nil {
		t.Fatal("expected error for unmapped account")
	}
}

func TestEvaluateASGManagedSkipped(t *testing.T) {
	in := baseInput()
	in.ASGManaged = true
	plan, err := Evaluate(in)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if !plan.Skipped || plan.SkipReason != "auto-scaling-managed" {
		t.Fatalf("expected ASG skip, got %+v", plan)
	}
	if len(plan.TagsToAdd) != 0 {
		t.Fatal("skipped resource must not get tags")
	}
}

func TestEvaluateAlreadyCompliant(t *testing.T) {
	in := baseInput()
	in.ExistingTags = map[string]string{
		"environment": "dev",
		"createdby":   "assumed-role/TagEnforcerRole/deploy-session",
		"managedby":   "team-infra",
	}
	plan, err := Evaluate(in)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(plan.TagsToAdd) != 0 {
		t.Fatalf("expected no tags to add: %+v", plan.TagsToAdd)
	}
	if len(plan.Conflicts) != 0 {
		t.Fatalf("expected no conflicts: %+v", plan.Conflicts)
	}
}

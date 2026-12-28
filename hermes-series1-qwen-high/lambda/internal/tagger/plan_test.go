package tagger

import (
	"testing"

	"tagpipeline/internal/events"
)

func TestBuildEnforcesEnvironmentFromAccountMapping(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:          "i-1",
		SourceAccount:       "111111111111",
		Region:              "us-east-1",
		AccountEnvironments: map[string]string{"111111111111": "dev"},
		CallerCreatedBy:     "assumed-role/DeployRole/sess",
		CreationTags: []events.Tag{
			{Key: "managedby", Value: "terraform"},
		},
		RequiredTags: RequiredKeys,
	})
	assertHasTag(t, plan.Desired, "environment", "dev")
	assertHasTag(t, plan.Desired, "createdby", "assumed-role/DeployRole/sess")
	assertHasTag(t, plan.Desired, "managedby", "terraform")
	if len(plan.MissingRequired) != 0 {
		t.Errorf("unexpected missing required: %+v", plan.MissingRequired)
	}
}

func assertHasTag(t *testing.T, tags []Tag, key, wantValue string) {
	t.Helper()
	for _, tg := range tags {
		if tg.Key == key {
			if wantValue != "" && tg.Value != wantValue {
				t.Errorf("tag %s = %q, want %q", key, tg.Value, wantValue)
			}
			return
		}
	}
	t.Errorf("tag %q missing from %+v", key, tags)
}

func assertNoTag(t *testing.T, tags []Tag, key string) {
	t.Helper()
	for _, tg := range tags {
		if tg.Key == key {
			t.Errorf("tag %q unexpectedly present with value %q", key, tg.Value)
		}
	}
}

func TestBuildPreservesExistingValidTags(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:          "vol-1",
		SourceAccount:       "222222222222",
		AccountEnvironments: map[string]string{"222222222222": "qa"},
		CallerCreatedBy:     "arn:aws:iam::222222222222:user/alice",
		CreationTags: []events.Tag{
			{Key: "managedby", Value: "terraform"},
		},
		ExistingTags: []Tag{
			{Key: "team", Value: "platform"},
			{Key: "cost-center", Value: "cc-123"},
		},
		ExistingTagsKnown: true,
	})
	// Existing unrelated tags are preserved and not re-applied.
	assertNoTag(t, plan.Desired, "team")
	assertNoTag(t, plan.Desired, "cost-center")
	// managedby from creation tags is applied.
	assertHasTag(t, plan.Desired, "managedby", "terraform")
	assertHasTag(t, plan.Desired, "environment", "qa")
	if len(plan.Conflicts) != 0 {
		t.Errorf("unexpected conflicts: %+v", plan.Conflicts)
	}
	if len(plan.MissingRequired) != 0 {
		t.Errorf("unexpected missing: %+v", plan.MissingRequired)
	}
}

func TestBuildReportsConflictsNeverOverwrites(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:          "orders-db",
		SourceAccount:       "333333333333",
		AccountEnvironments: map[string]string{"333333333333": "prod"},
		CallerCreatedBy:     "assumed-role/DbRole/sess",
		CreationTags: []events.Tag{
			{Key: "managedby", Value: "terraform"},
		},
		ExistingTags: []Tag{
			{Key: "environment", Value: "staging"}, // disagrees with mapping
		},
		ExistingTagsKnown: true,
	})
	if len(plan.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %+v", plan.Conflicts)
	}
	c := plan.Conflicts[0]
	if c.Key != "environment" || c.ExistingValue != "staging" || c.DesiredValue != "prod" {
		t.Errorf("conflict = %+v", c)
	}
	// Existing value is preserved: environment must NOT be in Desired.
	assertNoTag(t, plan.Desired, "environment")
}

func TestBuildMissingRequiredTags(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:          "i-no-tags",
		SourceAccount:       "999999999999",
		AccountEnvironments: map[string]string{}, // unmapped
		CallerCreatedBy:     "",                  // cannot derive
	})
	if len(plan.MissingRequired) != 2 {
		t.Fatalf("expected managedby+createdby missing, got %+v", plan.MissingRequired)
	}
	if plan.Compliant() {
		t.Error("plan with missing required tags should not be compliant")
	}
}

func TestBuildDefaultEnvironmentWhenUnmapped(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:         "i-unmapped",
		SourceAccount:      "999999999999",
		DefaultEnvironment: "dev",
		CallerCreatedBy:    "arn:aws:iam::999999999999:user/x",
		CreationTags: []events.Tag{
			{Key: "managedby", Value: "manual"},
		},
	})
	assertHasTag(t, plan.Desired, "environment", "dev")
	if plan.Compliant() != true {
		t.Errorf("expected compliant plan, missing=%v", plan.MissingRequired)
	}
}

func TestBuildExistingTagAlreadyCompliant(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:          "i-compliant",
		SourceAccount:       "111111111111",
		AccountEnvironments: map[string]string{"111111111111": "dev"},
		CallerCreatedBy:     "assumed-role/R/s",
		CreationTags: []events.Tag{
			{Key: "managedby", Value: "terraform"},
		},
		ExistingTags: []Tag{
			{Key: "environment", Value: "dev"},            // matches
			{Key: "createdby", Value: "assumed-role/R/s"}, // matches
			{Key: "managedby", Value: "terraform"},        // matches
		},
		ExistingTagsKnown: true,
	})
	if len(plan.Desired) != 0 {
		t.Errorf("expected no desired tags, got %+v", plan.Desired)
	}
	if len(plan.Conflicts) != 0 {
		t.Errorf("unexpected conflicts: %+v", plan.Conflicts)
	}
	if !plan.Compliant() {
		t.Error("expected compliant")
	}
}

func TestBuildSkippedResourceNotCompliant(t *testing.T) {
	plan := Plan{ResourceID: "i-asg", SkipReason: "auto scaling managed"}
	if plan.Compliant() {
		t.Error("skipped plans must not report compliant")
	}
}

func TestBuildCaseInsensitiveKeys(t *testing.T) {
	plan := Build(PlanInput{
		ResourceID:          "i-case",
		SourceAccount:       "111111111111",
		AccountEnvironments: map[string]string{"111111111111": "dev"},
		CallerCreatedBy:     "user",
		CreationTags: []events.Tag{
			{Key: "ManagedBy", Value: "terraform"},
		},
		ExistingTags: []Tag{
			{Key: "MANAGEDBY", Value: "terraform"}, // different case, same value
		},
		ExistingTagsKnown: true,
	})
	// ManagedBy already exists with the same value (case-insensitive) -> preserved, no conflict.
	assertNoTag(t, plan.Desired, "managedby")
	assertNoTag(t, plan.Desired, "ManagedBy")
	if len(plan.Conflicts) != 0 {
		t.Errorf("unexpected conflicts: %+v", plan.Conflicts)
	}
}

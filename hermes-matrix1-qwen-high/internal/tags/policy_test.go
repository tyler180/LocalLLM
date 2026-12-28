package tags

import (
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

func testPolicy() Policy {
	return Policy{
		Environments: EnvironmentMap{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		ManagedByValue: "platform-team",
		SkipASGManaged: true,
		AllowedRoleARNs: map[string]bool{
			"arn:aws:iam::111111111111:role/PlatformDeployRole": true,
			"arn:aws:iam::333333333333:role/DataAnalystRole":    true,
		},
	}
}

func instanceTarget(id, account, caller string) events.Target {
	return events.Target{
		Type: events.ResourceEC2Instance, ID: id, AccountID: account,
		CallerARN: caller, Region: "us-east-1", EventID: "e1",
	}
}

func TestEvaluate_AllMissing_ProducesMutations(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	target := instanceTarget("i-1", "111111111111", "arn:aws:iam::111111111111:role/PlatformDeployRole")
	findings, mutations, err := ev.Evaluate(target, nil)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(mutations) != 3 {
		t.Errorf("expected 3 mutations, got %v", mutations)
	}
	if mutations[TagEnvironment] != "dev" {
		t.Errorf("environment mutation = %q", mutations[TagEnvironment])
	}
	if mutations[TagCreatedBy] != "arn:aws:iam::111111111111:role/PlatformDeployRole" {
		t.Errorf("createdby mutation = %q", mutations[TagCreatedBy])
	}
	if mutations[TagManagedBy] != "platform-team" {
		t.Errorf("managedby mutation = %q", mutations[TagManagedBy])
	}
	violations := 0
	for _, f := range findings {
		if f.Severity == SeverityViolation {
			violations++
		}
	}
	if violations != 3 {
		t.Errorf("expected 3 violations, got %d", violations)
	}
}

func TestEvaluate_PreservesExistingValidTags(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	caller := "arn:aws:iam::111111111111:role/PlatformDeployRole"
	target := instanceTarget("i-1", "111111111111", caller)
	existing := map[string]string{
		TagEnvironment: "dev",
		TagCreatedBy:   caller,
		TagManagedBy:   "terraform",
	}
	findings, mutations, err := ev.Evaluate(target, existing)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(mutations) != 0 {
		t.Errorf("expected no mutations, got %v", mutations)
	}
	for _, f := range findings {
		if f.Severity != SeverityCompliant {
			t.Errorf("expected compliant finding, got %+v", f)
		}
	}
}

func TestEvaluate_ConflictReportedNotOverwritten(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	target := instanceTarget("i-1", "111111111111", "arn:aws:iam::111111111111:role/PlatformDeployRole")
	existing := map[string]string{
		TagEnvironment: "prod", // conflicts with account mapping (dev)
		TagCreatedBy:   "someone-else",
	}
	findings, mutations, err := ev.Evaluate(target, existing)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if _, ok := mutations[TagEnvironment]; ok {
		t.Error("environment conflict must not produce a mutation")
	}
	if _, ok := mutations[TagCreatedBy]; ok {
		t.Error("createdby conflict must not produce a mutation")
	}
	conflicts := map[string]bool{}
	for _, f := range findings {
		if f.Severity == SeverityConflict {
			conflicts[f.Tag] = true
			if f.Existing == "" || f.Expected == "" {
				t.Errorf("conflict finding missing context: %+v", f)
			}
		}
	}
	if !conflicts[TagEnvironment] || !conflicts[TagCreatedBy] {
		t.Errorf("expected conflicts on environment and createdby, got %v", conflicts)
	}
}

func TestEvaluate_UnmappedAccountViolation(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	target := instanceTarget("i-1", "999999999999", "arn:aws:iam::111111111111:role/PlatformDeployRole")
	_, mutations, err := ev.Evaluate(target, nil)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if _, ok := mutations[TagEnvironment]; ok {
		t.Error("unmapped account must not guess an environment")
	}
}

func TestEvaluate_DefaultEnvironmentUsed(t *testing.T) {
	p := testPolicy()
	p.DefaultEnvironment = "dev"
	p.Environments = EnvironmentMap{}
	ev := NewEvaluator(p)
	target := instanceTarget("i-1", "999999999999", "arn:aws:iam::111111111111:role/PlatformDeployRole")
	_, mutations, err := ev.Evaluate(target, nil)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if mutations[TagEnvironment] != "dev" {
		t.Errorf("expected default env mutation, got %v", mutations)
	}
}

func TestEvaluate_NonAllowlistedRoleRejected(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	target := instanceTarget("i-1", "555555555555", "arn:aws:iam::555555555555:role/Rogue")
	_, _, err := ev.Evaluate(target, nil)
	if err == nil {
		t.Fatal("expected rejection for non-allowlisted role")
	}
}

func TestEvaluate_ASGSkipped(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	target := instanceTarget("i-1", "111111111111", "arn:aws:iam::111111111111:role/X")
	target.ASGManaged = true
	findings, mutations, err := ev.Evaluate(target, nil)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(mutations) != 0 {
		t.Errorf("ASG-managed instance must not be mutated: %v", mutations)
	}
	if len(findings) != 1 || findings[0].Severity != SeveritySkipped {
		t.Errorf("expected single skipped finding, got %+v", findings)
	}
}

func TestEvaluate_ManagedByMissingNoDefault(t *testing.T) {
	p := testPolicy()
	p.ManagedByValue = ""
	ev := NewEvaluator(p)
	target := instanceTarget("i-1", "111111111111", "arn:aws:iam::111111111111:role/PlatformDeployRole")
	findings, mutations, err := ev.Evaluate(target, nil)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if _, ok := mutations[TagManagedBy]; ok {
		t.Error("must not write managedby without a configured default")
	}
	found := false
	for _, f := range findings {
		if f.Tag == TagManagedBy && f.Severity == SeverityViolation {
			found = true
		}
	}
	if !found {
		t.Error("expected managedby violation")
	}
}

func TestEvaluate_EmptyTargetID(t *testing.T) {
	ev := NewEvaluator(testPolicy())
	if _, _, err := ev.Evaluate(events.Target{}, nil); err == nil {
		t.Error("expected error for empty target ID")
	}
}

func TestMergeTags_ExistingWins(t *testing.T) {
	merged := mergeTags(
		map[string]string{"environment": "prod"},
		map[string]string{"environment": "dev", "Name": "x"},
	)
	if merged["environment"] != "prod" {
		t.Errorf("existing tag should win, got %q", merged["environment"])
	}
	if merged["Name"] != "x" {
		t.Error("request-only tag lost")
	}
}

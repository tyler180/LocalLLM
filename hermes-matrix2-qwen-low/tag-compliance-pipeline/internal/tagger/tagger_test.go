package tagger

import (
	"context"
	"errors"
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

func newPlanner() *Planner {
	return &Planner{
		EnvironmentFn: func(account string) string {
			switch account {
			case "111111111111":
				return "dev"
			case "333333333333":
				return "prod"
			default:
				return ""
			}
		},
		ManagedByValue: "tag-compliance-pipeline",
		RequiredTags:   []string{"environment", "createdby", "managedby"},
	}
}

func sampleEvent() *events.Event {
	return &events.Event{
		EventID:     "e1",
		AccountID:   "111111111111",
		Region:      "us-east-1",
		EventType:   events.EventRunInstances,
		ResourceIDs: []string{"i-1"},
		CallerArn:   "arn:aws:sts::111111111111:assumed-role/OrgRole/sess",
		CallerType:  "AssumeRole",
	}
}

func TestPlanAddsMissingTags(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	existing := map[string]*TaggedResource{
		"i-1": {ID: "i-1", Tags: []Tag{{Key: "Name", Value: "web"}}},
	}
	plans := p.PlanFor(ev, KindEC2Instance, existing, nil)
	if len(plans) != 1 {
		t.Fatalf("plans = %d", len(plans))
	}
	pl := plans[0]
	if len(pl.Add) != 3 {
		t.Errorf("Add = %v", pl.Add)
	}
	if len(pl.Conflicts) != 0 || len(pl.Preserved) != 0 {
		t.Errorf("unexpected conflicts/preserved: %+v", pl)
	}
}

func TestPlanPreservesValidAndReportsConflicts(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	existing := map[string]*TaggedResource{
		"i-1": {ID: "i-1", Tags: []Tag{
			{Key: "environment", Value: "dev"},        // valid, preserved
			{Key: "createdby", Value: "someone-else"}, // conflict
		}},
	}
	plans := p.PlanFor(ev, KindEC2Instance, existing, nil)
	pl := plans[0]
	if len(pl.Preserved) != 1 || pl.Preserved[0].Key != "environment" {
		t.Errorf("Preserved = %v", pl.Preserved)
	}
	if len(pl.Conflicts) != 1 || pl.Conflicts[0].Key != "createdby" || pl.Conflicts[0].Value != "someone-else" {
		t.Errorf("Conflicts = %v", pl.Conflicts)
	}
	// Only managedby is missing; conflicting tag must NOT be overwritten.
	if len(pl.Add) != 1 || pl.Add[0].Key != "managedby" {
		t.Errorf("Add = %v", pl.Add)
	}
}

func TestPlanIdempotentWhenAlreadyTagged(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	existing := map[string]*TaggedResource{
		"i-1": {ID: "i-1", Tags: []Tag{
			{Key: "environment", Value: "dev"},
			{Key: "createdby", Value: "assumed-role/OrgRole/sess"},
			{Key: "managedby", Value: "tag-compliance-pipeline"},
		}},
	}
	plans := p.PlanFor(ev, KindEC2Instance, existing, nil)
	pl := plans[0]
	if len(pl.Add) != 0 {
		t.Errorf("expected no adds on re-delivery, got %v", pl.Add)
	}
	if len(pl.Preserved) != 3 {
		t.Errorf("Preserved = %v", pl.Preserved)
	}
}

func TestPlanSkipsAutoScalingInstances(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	existing := map[string]*TaggedResource{
		"i-1": {ID: "i-1", Tags: []Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}}},
	}
	plans := p.PlanFor(ev, KindEC2Instance, existing, map[string]bool{"i-1": true})
	if !plans[0].Skipped || plans[0].SkipReason != "auto-scaling-managed" {
		t.Errorf("plan = %+v", plans[0])
	}
}

func TestPlanHandlesMissingResource(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	plans := p.PlanFor(ev, KindEC2Instance, map[string]*TaggedResource{}, nil)
	if !plans[0].Skipped || plans[0].SkipReason != "resource-not-found" {
		t.Errorf("plan = %+v", plans[0])
	}
}

func TestPlanMultipleResources(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	ev.ResourceIDs = []string{"i-b", "i-a"}
	existing := map[string]*TaggedResource{
		"i-a": {ID: "i-a"},
		"i-b": {ID: "i-b"},
	}
	plans := p.PlanFor(ev, KindEC2Instance, existing, nil)
	if plans[0].ResourceID != "i-a" || plans[1].ResourceID != "i-b" {
		t.Errorf("expected sorted plans, got %v %v", plans[0].ResourceID, plans[1].ResourceID)
	}
}

func TestRequiredDropsUnmappedEnvironment(t *testing.T) {
	p := newPlanner()
	ev := sampleEvent()
	ev.AccountID = "999999999999" // unmapped -> empty environment
	req := p.Required(ev)
	for _, tag := range req {
		if tag.Key == "environment" {
			t.Errorf("environment should be dropped when unmapped, got %+v", req)
		}
	}
}

// --- Applier tests ---

type fakeClient struct {
	createCalls int
	createErr   error
	failFirstN  int
	failAll     bool
	describeErr error
}

func (f *fakeClient) Describe(ctx context.Context, account, roleARN, region string, kind ResourceKind, id string) (*TaggedResource, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	return &TaggedResource{ID: id}, nil
}

func (f *fakeClient) CreateTags(ctx context.Context, account, roleARN, region string, kind ResourceKind, id string, tags []Tag) error {
	f.createCalls++
	if f.createErr != nil && (f.failAll || f.createCalls <= f.failFirstN) {
		return f.createErr
	}
	return nil
}

func TestApplierDryRunDoesNotCallAWS(t *testing.T) {
	fc := &fakeClient{}
	a := &Applier{Client: fc, DryRun: true, MaxAttempts: 3}
	pl := Plan{ResourceID: "i-1", Add: []Tag{{Key: "managedby", Value: "x"}}}
	res := a.Apply(context.Background(), "111111111111", "", "us-east-1", KindEC2Instance, pl)
	if fc.createCalls != 0 {
		t.Errorf("dry run called CreateTags %d times", fc.createCalls)
	}
	if res.Err != nil || len(res.Applied) != 1 || !res.DryRun {
		t.Errorf("res = %+v", res)
	}
}

func TestApplierRetriesThrottlingThenSucceeds(t *testing.T) {
	fc := &fakeClient{createErr: &ThrottleError{Op: "CreateTags"}, failFirstN: 2}
	a := &Applier{Client: fc, DryRun: false, MaxAttempts: 5}
	pl := Plan{ResourceID: "i-1", Add: []Tag{{Key: "managedby", Value: "x"}}}
	res := a.Apply(context.Background(), "111111111111", "", "us-east-1", KindEC2Instance, pl)
	if res.Err != nil {
		t.Fatalf("expected success after retries, got %v", res.Err)
	}
	if fc.createCalls != 3 {
		t.Errorf("createCalls = %d, want 3", fc.createCalls)
	}
}

func TestApplierExhaustsRetriesOnThrottling(t *testing.T) {
	fc := &fakeClient{createErr: &ThrottleError{Op: "CreateTags"}, failAll: true}
	a := &Applier{Client: fc, DryRun: false, MaxAttempts: 3}
	pl := Plan{ResourceID: "i-1", Add: []Tag{{Key: "managedby", Value: "x"}}}
	res := a.Apply(context.Background(), "111111111111", "", "us-east-1", KindEC2Instance, pl)
	if res.Err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if !IsRetriable(res.Err) {
		t.Errorf("expected retriable error, got %v", res.Err)
	}
	if fc.createCalls != 3 {
		t.Errorf("createCalls = %d, want 3", fc.createCalls)
	}
}

func TestApplierNonRetriableFailsFast(t *testing.T) {
	fc := &fakeClient{createErr: errors.New("InvalidPermission.NotFound: some permanent error"), failAll: true}
	a := &Applier{Client: fc, DryRun: false, MaxAttempts: 5}
	pl := Plan{ResourceID: "i-1", Add: []Tag{{Key: "managedby", Value: "x"}}}
	res := a.Apply(context.Background(), "111111111111", "", "us-east-1", KindEC2Instance, pl)
	if res.Err == nil {
		t.Fatal("expected error")
	}
	if fc.createCalls != 1 {
		t.Errorf("createCalls = %d, want 1 (no retry on permanent error)", fc.createCalls)
	}
}

func TestApplierRespectsCancellation(t *testing.T) {
	fc := &fakeClient{createErr: &ThrottleError{Op: "CreateTags"}, failAll: true}
	a := &Applier{Client: fc, DryRun: false, MaxAttempts: 100}
	ctx, cancel := context.WithCancel(context.Background())
	go cancel()
	pl := Plan{ResourceID: "i-1", Add: []Tag{{Key: "managedby", Value: "x"}}}
	res := a.Apply(ctx, "111111111111", "", "us-east-1", KindEC2Instance, pl)
	if !errors.Is(res.Err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", res.Err)
	}
	if fc.createCalls > 2 {
		t.Errorf("cancellation not respected: createCalls = %d", fc.createCalls)
	}
}

func TestIsRetriableClassification(t *testing.T) {
	if !IsRetriable(&ThrottleError{}) {
		t.Error("ThrottleError should be retriable")
	}
	if !IsRetriable(errors.New("ThrottlingException: Rate exceeded")) {
		t.Error("throttling message should be retriable")
	}
	if IsRetriable(errors.New("InvalidAuthToken")) {
		t.Error("InvalidAuthToken should not be retriable")
	}
	if IsRetriable(ErrResourceNotFound) {
		t.Error("not-found should not be retriable")
	}
}

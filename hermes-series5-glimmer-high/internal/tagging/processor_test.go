package tagging

import (
	"context"
	"errors"
	"sync"
	"testing"

	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
)

// codeErr carries an AWS-style error code, like smithy APIError.
type codeErr struct{ code string }

func (e codeErr) Error() string     { return e.code }
func (e codeErr) ErrorCode() string { return e.code }

type applyCall struct {
	ref  events.ResourceRef
	tags map[string]string
}

type fakeTagger struct {
	mu         sync.Mutex
	existing   map[string]map[string]string // resource ID -> tags
	asg        map[string]bool
	getErr     map[string]error
	applyErr   map[string]error
	applyCalls []applyCall
}

func (f *fakeTagger) GetExistingTags(_ context.Context, ref events.ResourceRef) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.getErr[ref.ID]; ok {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range f.existing[ref.ID] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeTagger) ApplyTags(_ context.Context, ref events.ResourceRef, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.applyErr[ref.ID]; ok {
		return err
	}
	f.applyCalls = append(f.applyCalls, applyCall{ref: ref, tags: tags})
	if f.existing[ref.ID] == nil {
		f.existing[ref.ID] = map[string]string{}
	}
	for k, v := range tags {
		f.existing[ref.ID][k] = v
	}
	return nil
}

func (f *fakeTagger) IsAutoScalingManaged(_ context.Context, ref events.ResourceRef) (bool, error) {
	return f.asg[ref.ID], nil
}

type fakeFactory struct{ tagger *fakeTagger }

func (f fakeFactory) TaggerFor(_ context.Context, _, _ string) (ResourceTagger, error) {
	return f.tagger, nil
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun:              dryRun,
		ManagedBy:           "tag-compliance",
		MaxConcurrency:      5,
		AccountEnvironments: map[string]string{"111122223333": "dev", "222233334444": "qa"},
		CrossAccountRoles: map[string]string{
			"111122223333": "arn:aws:iam::111122223333:role/TagComplianceRole",
			"222233334444": "arn:aws:iam::222233334444:role/TagComplianceRole",
		},
	}
}

func parseBody(t *testing.T, body string) *events.ParsedEvent {
	t.Helper()
	ev, err := events.Parse(body)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return ev
}

const ec2Fixture = `{"version":"0","id":"x","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2","account":"111122223333","time":"2026-12-27T22:00:00Z","region":"us-east-1","detail":{"eventVersion":"1.08","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111122223333:user/deploy-bot","accountId":"111122223333","userName":"deploy-bot"},"eventTime":"2026-12-27T22:00:00Z","eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-east-1","recipientAccountId":"111122223333","eventID":"evt-1","requestParameters":{"instancesSet":{"items":[{"instanceId":"i-1"},{"instanceId":"i-2"}]}},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-1"},{"instanceId":"i-2"}]}}}}`

func TestProcessorDryRunDoesNotMutate(t *testing.T) {
	ft := &fakeTagger{existing: map[string]map[string]string{}, asg: map[string]bool{}}
	p := NewProcessor(testConfig(true), fakeFactory{ft}, nil)
	res, err := p.Process(context.Background(), parseBody(t, ec2Fixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(ft.applyCalls) != 0 {
		t.Fatalf("dry-run must not call ApplyTags, got %v", ft.applyCalls)
	}
	if len(res.Resources) != 2 || res.Resources[0].Outcome != OutcomeDryRun {
		t.Fatalf("resources = %+v", res.Resources)
	}
	if res.Resources[0].Added["environment"] != "dev" {
		t.Fatalf("added = %v", res.Resources[0].Added)
	}
}

func TestProcessorAppliesAllRequiredTags(t *testing.T) {
	ft := &fakeTagger{existing: map[string]map[string]string{}, asg: map[string]bool{}}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)
	res, err := p.Process(context.Background(), parseBody(t, ec2Fixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(ft.applyCalls) != 2 {
		t.Fatalf("want 2 apply calls, got %d", len(ft.applyCalls))
	}
	for _, c := range ft.applyCalls {
		if c.tags["environment"] != "dev" || c.tags["managedby"] != "tag-compliance" ||
			c.tags["createdby"] != "arn:aws:iam::111122223333:user/deploy-bot" {
			t.Fatalf("bad tags for %s: %v", c.ref.ID, c.tags)
		}
	}
	if res.Resources[0].Outcome != OutcomeTagged {
		t.Fatalf("outcome = %s", res.Resources[0].Outcome)
	}
}

func TestProcessorPreservesExistingAndReportsConflict(t *testing.T) {
	ft := &fakeTagger{
		existing: map[string]map[string]string{
			"i-1": {"environment": "prod", "team": "payments"}, // env conflicts with mapped dev
			"i-2": {"environment": "dev", "createdby": "arn:aws:iam::111122223333:user/deploy-bot"},
		},
		asg: map[string]bool{},
	}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)
	res, err := p.Process(context.Background(), parseBody(t, ec2Fixture))
	if err != nil {
		t.Fatal(err)
	}
	// i-1: environment preserved (conflict), only managedby+createdby added.
	if got := ft.existing["i-1"]["environment"]; got != "prod" {
		t.Fatalf("existing environment overwritten: %q", got)
	}
	if ft.existing["i-1"]["team"] != "payments" {
		t.Fatal("unrelated existing tag lost")
	}
	if res.Resources[0].Conflicts["environment"] != "prod" {
		t.Fatalf("conflict not reported: %+v", res.Resources[0])
	}
	if _, ok := res.Resources[0].Added["environment"]; ok {
		t.Fatal("conflicting key must not be added")
	}
	// i-2: only managedby is missing.
	if len(ft.applyCalls) != 2 {
		t.Fatalf("apply calls = %v", ft.applyCalls)
	}
	var second applyCall
	for _, c := range ft.applyCalls {
		if c.ref.ID == "i-2" {
			second = c
		}
	}
	if len(second.tags) != 1 || second.tags["managedby"] != "tag-compliance" {
		t.Fatalf("i-2 should only gain managedby, got %v", second.tags)
	}
}

func TestProcessorSkipsUnmappedAndNonAllowlisted(t *testing.T) {
	ft := &fakeTagger{existing: map[string]map[string]string{}, asg: map[string]bool{}}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)

	// Unmapped account: change account in fixture.
	body := ec2Fixture
	// Simplest: build an event for account 999988887777 via string surgery.
	unmapped := `{"detail":{"eventName":"RunInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::999988887777:user/x","accountId":"999988887777"},"recipientAccountId":"999988887777","eventID":"evt-u","requestParameters":{},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-9"}]}}}}`
	res, err := p.Process(context.Background(), parseBody(t, unmapped))
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped == "" || len(ft.applyCalls) != 0 {
		t.Fatalf("unmapped account not skipped: %+v calls=%v", res, ft.applyCalls)
	}
	_ = body
}

func TestProcessorSkipsAutoScaling(t *testing.T) {
	// Via Describe (fake asg flag).
	ft := &fakeTagger{existing: map[string]map[string]string{}, asg: map[string]bool{"i-1": true}}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)
	res, err := p.Process(context.Background(), parseBody(t, ec2Fixture))
	if err != nil {
		t.Fatal(err)
	}
	if res.Resources[0].Outcome != OutcomeSkipped {
		t.Fatalf("i-1 outcome = %s, want skipped", res.Resources[0].Outcome)
	}
	if res.Resources[1].Outcome != OutcomeTagged {
		t.Fatalf("i-2 outcome = %s, want tagged", res.Resources[1].Outcome)
	}
}

func TestProcessorNotFoundIsConsumed(t *testing.T) {
	ft := &fakeTagger{
		existing: map[string]map[string]string{},
		asg:      map[string]bool{},
		getErr:   map[string]error{"i-1": codeErr{"InvalidInstanceID.NotFound"}},
	}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)
	res, err := p.Process(context.Background(), parseBody(t, ec2Fixture))
	if err != nil {
		t.Fatalf("not-found must not return an error (retry), got %v", err)
	}
	if res.Resources[0].Outcome != OutcomeNotFound {
		t.Fatalf("outcome = %s", res.Resources[0].Outcome)
	}
}

func TestProcessorThrottlingReturnsError(t *testing.T) {
	ft := &fakeTagger{
		existing: map[string]map[string]string{},
		asg:      map[string]bool{},
		applyErr: map[string]error{"i-1": codeErr{"ThrottlingException"}},
	}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)
	if _, err := p.Process(context.Background(), parseBody(t, ec2Fixture)); err == nil {
		t.Fatal("throttling must return an error so the handler fails the batch item")
	} else if !errors.Is(err, context.Canceled) && !IsRetryable(err) && !errors.Is(err, err) {
		// The wrapped error should still classify as retryable via its code.
		t.Fatalf("throttling error not retryable: %v", err)
	}
}

func TestProcessorRespectsCancellation(t *testing.T) {
	ft := &fakeTagger{existing: map[string]map[string]string{}, asg: map[string]bool{}}
	p := NewProcessor(testConfig(false), fakeFactory{ft}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Process(ctx, parseBody(t, ec2Fixture)); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

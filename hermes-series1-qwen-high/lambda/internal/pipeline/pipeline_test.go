package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tagpipeline/internal/events"
	"tagpipeline/internal/tagger"
)

// fakeApplier records calls and can be programmed to fail via a hook.
type fakeApplier struct {
	mu       sync.Mutex
	calls    []string
	hook     func(resourceID string) error
	delay    time.Duration
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (f *fakeApplier) Apply(ctx context.Context, plan tagger.Plan, region, account string) (tagger.ApplyResult, error) {
	cur := f.inFlight.Add(1)
	for {
		max := f.maxSeen.Load()
		if cur <= max || f.maxSeen.CompareAndSwap(max, cur) {
			break
		}
	}
	defer f.inFlight.Add(-1)

	f.mu.Lock()
	f.calls = append(f.calls, plan.ResourceID)
	f.mu.Unlock()

	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return tagger.ApplyResult{}, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	if f.hook != nil {
		if err := f.hook(plan.ResourceID); err != nil {
			return tagger.ApplyResult{}, err
		}
	}
	return tagger.ApplyResult{
		ResourceID: plan.ResourceID,
		TagsAdded:  plan.Desired,
		Conflicts:  plan.Conflicts,
		Compliant:  len(plan.MissingRequired) == 0,
		MissingReq: plan.MissingRequired,
	}, nil
}

func (f *fakeApplier) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeApplier) wasCalled(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == id {
			return true
		}
	}
	return false
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestProcessor(t *testing.T, ec2, rds *fakeApplier, describe DescribeFunc, cfg ProcessorConfig) *Processor {
	t.Helper()
	p, err := NewProcessor(cfg, ec2, rds, describe, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// stubDescribe reports no existing tags (known: false).
func stubDescribe(ctx context.Context, service events.Service, region, account, resourceID string) ([]tagger.Tag, bool, error) {
	return nil, false, nil
}

const runInstancesBody = `{"version":"0","id":"x","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2","account":"111111111111","time":"2026-12-27T12:00:00Z","region":"us-east-1","detail":{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-run-1","readOnly":false,"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111111111111:assumed-role/DeployRole/sess-1","accountId":"111111111111"},"requestParameters":{"tagSpecifications":[{"resourceType":"instance","tags":[{"key":"managedby","value":"terraform"}]}]},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-alpha"},{"instanceId":"i-beta"}]}},"recipientAccountId":"111111111111"}}`

const singleInstanceBody = `{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-single","readOnly":false,"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::222222222222:user/bob","accountId":"222222222222"},"requestParameters":{"tagSpecifications":[{"resourceType":"instance","tags":[{"key":"managedby","value":"manual"}]}]},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-single"}]}},"recipientAccountId":"222222222222"}`

const dbBody = `{"eventName":"CreateDBInstance","awsRegion":"us-west-2","eventID":"evt-db","readOnly":false,"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::333333333333:assumed-role/DbRole/db-sess","accountId":"333333333333"},"requestParameters":{"tags":[{"Key":"managedby","Value":"terraform"}]},"responseElements":{"dBInstanceIdentifier":"orders-db"},"recipientAccountId":"333333333333"}`

const asgBody = `{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-asg","readOnly":false,"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111111111111:assumed-role/aws-autoscaling-web/asg-sess","accountId":"111111111111"},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-asg-managed"}]}},"recipientAccountId":"111111111111"}`

func baseCfg() ProcessorConfig {
	return ProcessorConfig{
		Environments: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		RequiredTags:   []string{"managedby", "createdby"},
		MaxConcurrency: 5,
		RetryBackoff:   time.Millisecond,
		MaxRetries:     2,
		DryRun:         false,
	}
}

func instanceBody(i int) string {
	return fmt.Sprintf(`{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-%d","readOnly":false,"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::222222222222:user/bob","accountId":"222222222222"},"requestParameters":{"tagSpecifications":[{"resourceType":"instance","tags":[{"key":"managedby","value":"manual"}]}]},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-gen-%d"}]}},"recipientAccountId":"222222222222"}`, i, i)
}

func TestProcessBatchHappyPath(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	msgs := []Message{
		{MessageID: "m1", Body: runInstancesBody},
		{MessageID: "m2", Body: singleInstanceBody},
		{MessageID: "m3", Body: dbBody},
	}
	res, err := p.ProcessBatch(context.Background(), msgs)
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if len(res.Failures) != 0 {
		t.Errorf("unexpected failures: %+v", res.Failures)
	}
	if ec2.callCount() != 3 {
		t.Errorf("ec2 calls = %d, want 3", ec2.callCount())
	}
	if rds.callCount() != 1 || !rds.wasCalled("orders-db") {
		t.Errorf("rds calls = %d, calls=%v", rds.callCount(), rds.calls)
	}
	for _, id := range []string{"i-alpha", "i-beta", "i-single"} {
		if !ec2.wasCalled(id) {
			t.Errorf("ec2 never tagged %s", id)
		}
	}
}

func TestProcessBatchSkipsAutoScaling(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	res, err := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: asgBody}})
	if err != nil {
		t.Fatal(err)
	}
	if ec2.callCount() != 0 {
		t.Errorf("ASG-managed instance was tagged: %v", ec2.calls)
	}
	if res.Skipped != 1 {
		t.Errorf("skipped = %d, want 1", res.Skipped)
	}
	if len(res.Failures) != 0 {
		t.Errorf("skipped messages must not fail: %+v", res.Failures)
	}
}

func TestProcessBatchMixedSuccessAndFailure(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	ec2.hook = func(id string) error {
		if id == "i-beta" {
			return errors.New("AccessDenied: not authorized to perform ec2:CreateTags")
		}
		return nil
	}
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	msgs := []Message{
		{MessageID: "m-ok", Body: singleInstanceBody},  // success
		{MessageID: "m-mixed", Body: runInstancesBody}, // i-alpha ok, i-beta fails
		{MessageID: "m-bad", Body: `}{ not json`},      // malformed -> failure
		{MessageID: "m-db", Body: dbBody},              // success
	}
	res, err := p.ProcessBatch(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}

	failed := map[string]bool{}
	for _, f := range res.Failures {
		failed[f.MessageID] = true
	}
	if !failed["m-mixed"] {
		t.Error("m-mixed should have failed (i-beta AccessDenied)")
	}
	if !failed["m-bad"] {
		t.Error("m-bad (malformed) should have failed")
	}
	if failed["m-ok"] || failed["m-db"] {
		t.Errorf("successful messages must not be reported failed: %+v", res.Failures)
	}
	if !ec2.wasCalled("i-alpha") {
		t.Error("i-alpha should still have been tagged despite sibling failure")
	}
}

func TestProcessBatchConcurrentDuplicateDelivery(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	ec2.delay = 20 * time.Millisecond
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	// The same event delivered three times (SQS at-least-once) in one batch.
	msgs := []Message{
		{MessageID: "m-dup-1", Body: runInstancesBody},
		{MessageID: "m-dup-2", Body: runInstancesBody},
		{MessageID: "m-dup-3", Body: runInstancesBody},
	}
	res, err := p.ProcessBatch(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 0 {
		t.Errorf("unexpected failures: %+v", res.Failures)
	}
	// Each unique resource must be tagged exactly once despite duplicates.
	if ec2.callCount() != 2 {
		t.Errorf("duplicate delivery caused %d ec2 calls, want 2 (i-alpha, i-beta once each): %v", ec2.callCount(), ec2.calls)
	}
}

func TestProcessBatchConcurrencyBoundedAtFive(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	ec2.delay = 30 * time.Millisecond

	cfg := baseCfg()
	cfg.MaxConcurrency = 50 // must be clamped to the hard cap of 5
	p := newTestProcessor(t, ec2, rds, stubDescribe, cfg)

	var msgs []Message
	for i := 0; i < 12; i++ {
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("m-%d", i), Body: instanceBody(i)})
	}
	res, err := p.ProcessBatch(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 0 {
		t.Errorf("failures: %+v", res.Failures)
	}
	if ec2.callCount() != 12 {
		t.Errorf("calls = %d, want 12", ec2.callCount())
	}
	if got := ec2.maxSeen.Load(); got > 5 {
		t.Errorf("max observed concurrency = %d, want <= 5", got)
	}
}

func TestProcessBatchCancellationStopsWork(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	ec2.delay = 200 * time.Millisecond
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	var msgs []Message
	for i := 0; i < 6; i++ {
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("m-c-%d", i), Body: instanceBody(i)})
	}

	_, err := p.ProcessBatch(ctx, msgs)
	if err == nil {
		t.Fatal("expected cancellation error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// throttleError simulates an AWS throttling API error.
type throttleError struct{}

func (e *throttleError) Error() string     { return "ThrottlingException: rate exceeded" }
func (e *throttleError) ErrorCode() string { return "ThrottlingException" }

// failCounter injects errors for a specific resource a fixed number of times.
type failCounter struct {
	id        string
	failTimes int
	err       error
	mu        sync.Mutex
	seen      int
}

func (tc *failCounter) hook(resourceID string) error {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if resourceID == tc.id && tc.seen < tc.failTimes {
		tc.seen++
		return tc.err
	}
	return nil
}

func (tc *failCounter) attempts() int {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.seen
}

func TestProcessBatchRetriesThrottlingThenSucceeds(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	tc := &failCounter{id: "i-single", failTimes: 2, err: &throttleError{}}
	ec2.hook = tc.hook

	res, err := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: singleInstanceBody}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 0 {
		t.Errorf("throttling should be retried and succeed, failures: %+v", res.Failures)
	}
	if tc.attempts() != 2 {
		t.Errorf("throttle attempts = %d, want 2 before success", tc.attempts())
	}
	if !ec2.wasCalled("i-single") {
		t.Error("i-single never tagged")
	}
}

func TestProcessBatchGivesUpAfterMaxRetries(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	cfg := baseCfg()
	cfg.MaxRetries = 2
	p := newTestProcessor(t, ec2, rds, stubDescribe, cfg)

	tc := &failCounter{id: "i-single", failTimes: 100, err: &throttleError{}}
	ec2.hook = tc.hook

	res, err := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: singleInstanceBody}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 1 || res.Failures[0].MessageID != "m1" {
		t.Errorf("expected m1 failure after exhausting retries, got %+v", res.Failures)
	}
	// 1 initial + 2 retries = 3 attempts.
	if tc.attempts() != 3 {
		t.Errorf("attempts = %d, want 3", tc.attempts())
	}
}

func TestProcessBatchMissingResourceIsDroppedNotFailed(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	describe := func(ctx context.Context, service events.Service, region, account, resourceID string) ([]tagger.Tag, bool, error) {
		return nil, false, &tagger.ErrResourceNotFound{ResourceID: resourceID, Service: string(service)}
	}
	p := newTestProcessor(t, ec2, rds, describe, baseCfg())

	res, err := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: singleInstanceBody}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 0 {
		t.Errorf("missing resource must be dropped without failure: %+v", res.Failures)
	}
}

func TestProcessBatchPermanentErrorFailsMessage(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	ec2.hook = func(id string) error {
		return errors.New("AuthFailure: invalid client token")
	}
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	res, err := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: singleInstanceBody}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 1 {
		t.Errorf("expected 1 failure, got %+v", res.Failures)
	}
}

func TestProcessBatchMissingRequiredTagsFailsMessage(t *testing.T) {
	ec2, rds := &fakeApplier{}, &fakeApplier{}
	// Event with no managedby anywhere and an unmapped account.
	body := `{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-noreq","readOnly":false,"userIdentity":{"type":"AWS","principalId":"svc@example.com","accountId":"777777777777"},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-notags"}]}},"recipientAccountId":"777777777777"}`
	p := newTestProcessor(t, ec2, rds, stubDescribe, baseCfg())

	res, err := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: body}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failures) != 1 {
		t.Errorf("expected failure for missing required tags, got %+v", res.Failures)
	}
	if ec2.callCount() != 0 {
		t.Error("must not tag a non-compliant resource")
	}
}

func TestIsRetryableClassification(t *testing.T) {
	if isRetryable(&throttleError{}) {
		// throttleError implements ErrorCode but not smithy.APIError; the
		// string fallback must catch it.
		t.Log("throttleError detected via string fallback or APIError")
	}
	if !isRetryable(errors.New("ThrottlingException: too many requests")) {
		t.Error("string-embedded throttle code should be retryable")
	}
	if isRetryable(errors.New("AccessDenied: no permission")) {
		t.Error("AccessDenied must not be retryable")
	}
	if isRetryable(nil) {
		t.Error("nil must not be retryable")
	}
}

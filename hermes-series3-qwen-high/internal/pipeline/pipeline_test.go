package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tagcompliance/internal/awsclient"
	"tagcompliance/internal/config"
	"tagcompliance/internal/logx"
)

// discard is an io.Writer that drops everything; keeps test output clean.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func testLogger() *slog.Logger { return logx.New(discard{}, "error") }

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.LoadFromEnv(func(k string) string {
		switch k {
		case "ACCOUNT_ENVIRONMENTS_JSON":
			return `{"111111111111":"dev","222222222222":"prod","333333333333":"qa"}`
		case "CROSS_ACCOUNT_ROLES_JSON":
			return `{"111111111111":"arn:aws:iam::111111111111:role/TagPipeline","222222222222":"arn:aws:iam::222222222222:role/TagPipeline","333333333333":"arn:aws:iam::333333333333:role/TagPipeline"}`
		case "OWN_ACCOUNT_ID":
			return "111111111111"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", name))
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return string(data)
}

func TestProcessSingleInstanceTagsApplied(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{"Name": "web"}
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
	})

	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed ids: %v", res.FailedIDs())
	}
	calls := ec2.snapshot()
	if len(calls) != 1 {
		t.Fatalf("CreateTags calls = %d, want 1", len(calls))
	}
	got := calls[0].Tags
	if got["environment"] != "dev" {
		t.Errorf("environment = %q", got["environment"])
	}
	if got["managedby"] != "platform-team" {
		t.Errorf("managedby = %q", got["managedby"])
	}
	if got["createdby"] != "arn:aws:iam::111111111111:role/DeployRole" {
		t.Errorf("createdby = %q", got["createdby"])
	}
	if _, ok := got["Name"]; ok {
		t.Error("existing Name tag must not be overwritten")
	}
	// Verify merge onto the fake resource.
	if ec2.instanceTags["i-0abcdef1234567890"]["Name"] != "web" {
		t.Error("existing tag lost after CreateTags")
	}
}

func TestDryRunDoesNotTag(t *testing.T) {
	cfg := testConfig(t) // DryRun defaults to true
	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
	})

	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed: %v", res.FailedIDs())
	}
	if len(ec2.snapshot()) != 0 {
		t.Error("dry-run must not call CreateTags")
	}
	if ec2.callCount("DescribeInstances") != 1 {
		t.Error("dry-run should still describe to compute the plan")
	}
}

func TestMultiInstanceRunInstances(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	ec2 := newFakeEC2()
	for _, id := range []string{"i-0aaa1111111111111", "i-0bbb2222222222222", "i-0ccc3333333333333"} {
		ec2.instanceTags[id] = map[string]string{}
	}
	factory := newFakeFactory()
	factory.set("222222222222", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_multi.json")},
	})
	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed: %v", res.FailedIDs())
	}
	calls := ec2.snapshot()
	if len(calls) != 3 {
		t.Fatalf("CreateTags calls = %d, want 3 (one per instance)", len(calls))
	}
	for _, c := range calls {
		if c.Tags["environment"] != "prod" {
			t.Errorf("%s environment = %q", c.ID, c.Tags["environment"])
		}
	}
}

func TestAutoscalingInstanceSkipped(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	ec2 := newFakeEC2()
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_autoscaling.json")},
	})

	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed: %v", res.FailedIDs())
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Skipped != "autoscaling-managed" {
		t.Errorf("outcome = %+v, want skipped=autoscaling-managed", res.Outcomes)
	}
	if ec2.callCount("DescribeInstances") != 0 {
		t.Error("ASG instance must be skipped before any AWS call")
	}
}

func TestMissingResourceIsNotFatal(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	ec2 := newFakeEC2()
	ec2.missingIDs["i-0abcdef1234567890"] = true
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
	})

	if len(res.FailedIDs()) != 0 {
		t.Fatalf("missing resource should not fail the message: %v", res.FailedIDs())
	}
	if len(ec2.snapshot()) != 0 {
		t.Error("no tags should be applied to a missing resource")
	}
}

func TestConflictReportedNotOverwritten(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	ec2 := newFakeEC2()
	// environment already set to prod; account maps to dev -> conflict.
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{"environment": "prod"}
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
	})

	if len(res.FailedIDs()) != 0 {
		t.Fatalf("conflict should not fail the message: %v", res.FailedIDs())
	}
	// environment must not appear in CreateTags; missing keys must.
	calls := ec2.snapshot()
	if len(calls) != 1 {
		t.Fatalf("CreateTags calls = %d", len(calls))
	}
	if _, ok := calls[0].Tags["environment"]; ok {
		t.Error("conflicting tag environment must not be overwritten")
	}
	if _, ok := calls[0].Tags["managedby"]; !ok {
		t.Error("missing managedby should be added")
	}
	if ec2.instanceTags["i-0abcdef1234567890"]["environment"] != "prod" {
		t.Error("existing conflicting value was changed")
	}
}

func TestVolumeAndRDSFlows(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false

	ec2 := newFakeEC2()
	ec2.volumeTags["vol-0deadbeefcafe1234"] = map[string]string{}
	rds := newFakeRDS()
	rds.dbTags["orders-db-prod"] = map[string]string{}

	factory := newFakeFactory()
	factory.set("333333333333", ec2, rds)
	factory.set("222222222222", ec2, rds)

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "mv", Body: fixture(t, "createvolume.json")},
		{MessageID: "md", Body: fixture(t, "createdbinstance.json")},
	})
	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed: %v", res.FailedIDs())
	}
	volCalls := ec2.snapshot()
	if len(volCalls) != 1 || volCalls[0].ID != "vol-0deadbeefcafe1234" {
		t.Fatalf("volume tags = %+v", volCalls)
	}
	if volCalls[0].Tags["environment"] != "qa" {
		t.Errorf("volume environment = %q, want qa (account 333 maps to qa)", volCalls[0].Tags["environment"])
	}
	if len(rds.snapshot()) != 1 {
		t.Fatalf("AddTags calls = %d", len(rds.snapshot()))
	}
	if rds.snapshot()[0].Tags["environment"] != "prod" {
		t.Errorf("db environment = %q", rds.snapshot()[0].Tags["environment"])
	}
}

func TestThrottleRetriedThenSucceeds(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	cfg.RetryBaseDelay = time.Millisecond
	cfg.MaxRetries = 4

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	ec2.throttleBefore["DescribeInstances"] = 2
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
	})

	if len(res.FailedIDs()) != 0 {
		t.Fatalf("throttled call should be retried: %v", res.FailedIDs())
	}
	if ec2.callCount("DescribeInstances") != 3 {
		t.Errorf("Describe calls = %d, want 3 (2 throttle + 1 success)", ec2.callCount("DescribeInstances"))
	}
	if len(ec2.snapshot()) != 1 {
		t.Error("tags not applied after retry succeeded")
	}
}

func TestThrottleExhaustedFailsMessage(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	cfg.RetryBaseDelay = time.Millisecond
	cfg.MaxRetries = 2

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	ec2.throttleBefore["DescribeInstances"] = 10 // never succeeds
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
	})

	if len(res.FailedIDs()) != 1 || res.FailedIDs()[0] != "m1" {
		t.Fatalf("failed ids = %v, want [m1]", res.FailedIDs())
	}
	if ec2.callCount("DescribeInstances") != 2 {
		t.Errorf("calls = %d, want MaxRetries=2", ec2.callCount("DescribeInstances"))
	}
}

func TestMixedBatchPartialFailure(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())
	// Account 444444444444 is unmapped -> that message must fail; the
	// truncated JSON is malformed -> fail; the good one succeeds.

	badJSON := `{"id":"x","source":"aws.ec2"` // truncated
	unmapped := map[string]any{
		"id": "ev-unmapped", "source": "aws.ec2",
		"detail": map[string]any{
			"eventName": "CreateVolume", "eventSource": "ec2.amazonaws.com",
			"awsRegion":        "us-east-1",
			"userIdentity":     map[string]any{"type": "IAMUser", "accountId": "444444444444"},
			"responseElements": map[string]any{"volumeId": "vol-x"},
		},
	}
	unmappedJSON, _ := json.Marshal(unmapped)

	p := New(cfg, testLogger(), factory)
	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "ok", Body: fixture(t, "runinstances_single.json")},
		{MessageID: "bad", Body: badJSON},
		{MessageID: "unmapped", Body: string(unmappedJSON)},
	})

	failed := res.FailedIDs()
	if len(failed) != 2 {
		t.Fatalf("failed = %v, want [bad unmapped] in some order", failed)
	}
	failedSet := map[string]bool{}
	for _, id := range failed {
		failedSet[id] = true
	}
	if !failedSet["bad"] || !failedSet["unmapped"] {
		t.Errorf("failed set = %v", failedSet)
	}
	if len(ec2.snapshot()) != 1 {
		t.Error("the good message should still have been processed")
	}
}

func TestAPIErrorEventSkipped(t *testing.T) {
	cfg := testConfig(t)
	factory := newFakeFactory()
	p := New(cfg, testLogger(), factory)

	res := p.ProcessBatch(context.Background(), []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "api_error.json")},
	})
	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed: %v", res.FailedIDs())
	}
	if res.Outcomes[0].Skipped == "" {
		t.Error("expected API-error event to be skipped")
	}
}

func TestConcurrentDuplicateDeliveryIsIdempotent(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)

	body := fixture(t, "runinstances_single.json")
	msgs := make([]SQSMessage, 10)
	for i := range msgs {
		msgs[i] = SQSMessage{MessageID: "dup", Body: body}
	}

	var wg sync.WaitGroup
	var allFailed int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := p.ProcessBatch(context.Background(), msgs)
			if len(res.FailedIDs()) != 0 {
				atomic.AddInt32(&allFailed, 1)
			}
		}()
	}
	wg.Wait()

	if allFailed != 0 {
		t.Fatalf("%d concurrent duplicate batches failed", allFailed)
	}
	// Tags are idempotent: each batch applies the same missing tags; the
	// fake merges them, and the resource ends with the desired set.
	got := ec2.instanceTags["i-0abcdef1234567890"]
	for _, k := range []string{"environment", "managedby", "createdby"} {
		if got[k] == "" {
			t.Errorf("tag %s missing after duplicate delivery", k)
		}
	}
	if got["environment"] != "dev" {
		t.Errorf("environment = %q", got["environment"])
	}
}

func TestCancellationFailsUnprocessedMessages(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = false
	cfg.MaxConcurrency = 1

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	factory := newFakeFactory()
	factory.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), factory)

	// Cancel before processing: all messages must fail with
	// context.Canceled so SQS redelivers them.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	msgs := []SQSMessage{
		{MessageID: "m1", Body: fixture(t, "runinstances_single.json")},
		{MessageID: "m2", Body: fixture(t, "runinstances_single.json")},
	}
	res := p.ProcessBatch(ctx, msgs)

	if len(res.FailedIDs()) != 2 {
		t.Fatalf("failed = %v, want both messages failed under cancellation", res.FailedIDs())
	}
	for _, o := range res.Outcomes {
		if !errors.Is(o.Err, context.Canceled) {
			t.Errorf("outcome %s err = %v, want context.Canceled", o.MessageID, o.Err)
		}
	}
}

func TestConcurrencyBoundedAtFive(t *testing.T) {
	cfg := testConfig(t)

	// New clamps requested concurrency to [1,5].
	cfg.MaxConcurrency = 5
	if got := cap(New(cfg, testLogger(), newFakeFactory()).sem); got != 5 {
		t.Errorf("semaphore cap = %d, want 5", got)
	}
	cfg.MaxConcurrency = 20
	if got := cap(New(cfg, testLogger(), newFakeFactory()).sem); got != 5 {
		t.Errorf("semaphore cap = %d, want 5 (clamped)", got)
	}
	cfg.MaxConcurrency = 0
	if got := cap(New(cfg, testLogger(), newFakeFactory()).sem); got != 1 {
		t.Errorf("semaphore cap = %d, want 1 (floor)", got)
	}

	// Observed parallelism during a real batch never exceeds the cap.
	cfg.MaxConcurrency = 5
	tracker := &trackingFactory{inner: newFakeFactory(), inflight: new(int32), peak: new(int32)}

	ec2 := newFakeEC2()
	ec2.instanceTags["i-0abcdef1234567890"] = map[string]string{}
	tracker.inner.set("111111111111", ec2, newFakeRDS())

	p := New(cfg, testLogger(), tracker)
	msgs := make([]SQSMessage, 20)
	for i := range msgs {
		msgs[i] = SQSMessage{MessageID: "m", Body: fixture(t, "runinstances_single.json")}
	}
	res := p.ProcessBatch(context.Background(), msgs)
	if len(res.FailedIDs()) != 0 {
		t.Fatalf("failed: %v", res.FailedIDs())
	}
	if *tracker.peak > 5 {
		t.Errorf("peak concurrency = %d, want <= 5", *tracker.peak)
	}
}

// trackingFactory wraps fakeFactory and tracks in-flight ClientsForAccount
// calls to observe the pipeline's concurrency bound.
type trackingFactory struct {
	inner    *fakeFactory
	inflight *int32
	peak     *int32
}

func (t *trackingFactory) ClientsForAccount(ctx context.Context, accountID, region string) (awsclient.ClientBundle, error) {
	cur := atomic.AddInt32(t.inflight, 1)
	defer atomic.AddInt32(t.inflight, -1)
	for {
		peak := atomic.LoadInt32(t.peak)
		if cur <= peak || atomic.CompareAndSwapInt32(t.peak, peak, cur) {
			break
		}
	}
	return t.inner.ClientsForAccount(ctx, accountID, region)
}

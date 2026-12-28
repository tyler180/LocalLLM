package processor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/aws"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/dedup"
)

// ---------------------------------------------------------------------------
// fakes
// ---------------------------------------------------------------------------

type fakeLister struct {
	mu    sync.Mutex
	refs  []aws.ResourceRef
	err   error
	calls int32
	// failNth: if > 0, the nth call (1-based) returns err instead of refs.
	failNth int
}

func (f *fakeLister) ListCreatedResources(_ context.Context, _, _, _ string, _ map[string]any) ([]aws.ResourceRef, error) {
	n := atomic.AddInt32(&f.calls, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNth > 0 && int(n) == f.failNth {
		return nil, f.err
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.refs, nil
}

type fakeTagger struct {
	mu       sync.Mutex
	applied  map[string][]aws.Tag // resource ID -> tags
	err      error
	failIDs  map[string]error
	calls    int32
	failNth  int
	inFlight int32
	maxSeen  int32
}

func newFakeTagger() *fakeTagger {
	return &fakeTagger{applied: map[string][]aws.Tag{}, failIDs: map[string]error{}}
}

func (f *fakeTagger) ApplyTags(_ context.Context, _, _, _ string, resourceIDs []string, tags []aws.Tag) error {
	cur := atomic.AddInt32(&f.inFlight, 1)
	for {
		max := atomic.LoadInt32(&f.maxSeen)
		if cur <= max || atomic.CompareAndSwapInt32(&f.maxSeen, max, cur) {
			break
		}
	}
	defer atomic.AddInt32(&f.inFlight, -1)
	atomic.AddInt32(&f.calls, 1)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, id := range resourceIDs {
		if err, ok := f.failIDs[id]; ok {
			return err
		}
	}
	for _, id := range resourceIDs {
		f.applied[id] = append(f.applied[id], tags...)
	}
	return nil
}

func (f *fakeTagger) appliedTags(id string) []aws.Tag {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied[id]
}

// throttleErr simulates an AWS throttle response.
type throttleErr struct{}

func (throttleErr) Error() string   { return "ThrottlingException: Rate exceeded" }
func (throttleErr) Code() string    { return "ThrottlingException" }
func (throttleErr) Temporary() bool { return true }

func notFoundErr() error {
	return errors.New("InvalidVolume.NotFound: The volume 'vol-x' does not exist")
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func fixturePath(name string) string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "testdata", name)
}

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(fixturePath(name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.LoadFromMap(map[string]string{
		"TAG_ACCOUNT_ENVIRONMENTS": `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`,
		"TAG_MANAGEDBY":            "tag-compliance-pipeline",
		"TAG_DRY_RUN":              "true",
	})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func testConfigEnforce(t *testing.T) config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.DryRun = false
	return cfg
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func newEngine(t *testing.T, cfg config.Config, lister aws.Lister, tagger aws.Tagger) *Engine {
	t.Helper()
	cache := dedup.New(time.Hour, 1000, nil)
	return New(cfg, lister, tagger, cache, Options{
		MaxRetries: 2,
		Backoff:    time.Millisecond,
		Logger:     quietLogger(),
	})
}

// ---------------------------------------------------------------------------
// happy paths
// ---------------------------------------------------------------------------

func TestRunInstancesSingleDryRun(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-0d5e6f7a8b9c0d1e2", Region: "us-east-1", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfig(t), lister, tagger)

	result, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if retry {
		t.Error("dry-run success must not be retryable")
	}
	if result.Decision != ActionApply {
		t.Errorf("Decision = %q, want apply", result.Decision)
	}
	if result.CreatedBy != "assumed-role/AppDeployer" {
		t.Errorf("CreatedBy = %q", result.CreatedBy)
	}
	if len(result.Resources) != 1 {
		t.Fatalf("resources = %+v", result.Resources)
	}
	dec := result.Resources[0]
	if dec.Action != ActionApply {
		t.Errorf("resource action = %q, want apply", dec.Action)
	}
	// Dry run must not call the tagger.
	if tagger.calls != 0 {
		t.Errorf("dry-run called tagger %d times", tagger.calls)
	}
	// All three policy tags must be planned.
	got := map[string]string{}
	for _, tag := range dec.ApplyTags {
		got[tag.Key] = tag.Value
	}
	if got["environment"] != "dev" || got["managedby"] != "tag-compliance-pipeline" || got["createdby"] != "assumed-role/AppDeployer" {
		t.Errorf("planned tags = %v", got)
	}
}

func TestRunInstancesMultipleInstancesAllTagged(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{
		{Service: "ec2", ID: "i-0aaa1111222233334", Region: "eu-west-1", Account: "222222222222"},
		{Service: "ec2", ID: "i-0bbb5555666677778", Region: "eu-west-1", Account: "222222222222"},
		{Service: "ec2", ID: "i-0ccc9999000011112", Region: "eu-west-1", Account: "222222222222"},
	}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_multi.json"))

	if retry {
		t.Error("unexpected retry")
	}
	if len(result.Resources) != 3 {
		t.Fatalf("resources = %d, want 3", len(result.Resources))
	}
	for _, id := range []string{"i-0aaa1111222233334", "i-0bbb5555666677778", "i-0ccc9999000011112"} {
		tags := tagger.appliedTags(id)
		if len(tags) != 3 {
			t.Errorf("%s: applied %v, want 3 tags", id, tags)
		}
	}
	if result.Decision != ActionApply {
		t.Errorf("Decision = %q", result.Decision)
	}
}

func TestCreateVolumeTagged(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "vol-0f1e2d3c4b5a69870", Region: "us-west-2", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, _ := eng.Handle(context.Background(), loadFixture(t, "createvolume.json"))

	if result.Decision != ActionApply {
		t.Errorf("Decision = %q", result.Decision)
	}
	if result.CreatedBy != "iam-user/dba.ops" {
		t.Errorf("CreatedBy = %q, want iam-user/dba.ops", result.CreatedBy)
	}
	if len(tagger.appliedTags("vol-0f1e2d3c4b5a69870")) != 3 {
		t.Errorf("volume tags = %v", tagger.appliedTags("vol-0f1e2d3c4b5a69870"))
	}
}

func TestCreateDBInstanceTagged(t *testing.T) {
	arn := "arn:aws:rds:ap-southeast-2:333333333333:db:orders-prod-01"
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "rds", ID: arn, Region: "ap-southeast-2", Account: "333333333333",
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, _ := eng.Handle(context.Background(), loadFixture(t, "createdbinstance.json"))

	if result.Decision != ActionApply {
		t.Errorf("Decision = %q", result.Decision)
	}
	// invokedBy takes priority over the assumed role.
	if result.CreatedBy != "service/terraform.amazonaws.com" {
		t.Errorf("CreatedBy = %q", result.CreatedBy)
	}
	if len(tagger.appliedTags(arn)) != 3 {
		t.Errorf("rds tags = %v", tagger.appliedTags(arn))
	}
}

func TestServiceInvokedEvent(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-0dddd2222333344445", Region: "eu-west-1", Account: "222222222222",
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfig(t), lister, tagger)

	result, _ := eng.Handle(context.Background(), loadFixture(t, "runinstances_service_invoked.json"))

	if result.CreatedBy != "service/ecs-tasks.amazonaws.com" {
		t.Errorf("CreatedBy = %q", result.CreatedBy)
	}
}

// ---------------------------------------------------------------------------
// policy behavior
// ---------------------------------------------------------------------------

func TestExistingValidTagsPreservedAndConflictsReported(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-conflict", Region: "us-east-1", Account: "111111111111",
		Existing: []aws.Tag{
			{Key: "environment", Value: "staging"},               // wrong value -> conflict, preserved
			{Key: "Name", Value: "keep-me"},                      // untouched
			{Key: "managedby", Value: "tag-compliance-pipeline"}, // compliant
		},
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	body := loadFixture(t, "runinstances_single.json")
	result, _ := eng.Handle(context.Background(), body)

	// createdby is missing, so the event applies it while reporting the
	// environment conflict; the existing value is never overwritten.
	if result.Decision != ActionApply {
		t.Errorf("Decision = %q, want apply", result.Decision)
	}
	dec := result.Resources[0]
	if len(dec.Conflicts) != 1 || dec.Conflicts[0].Key != "environment" || dec.Conflicts[0].Existing != "staging" || dec.Conflicts[0].Desired != "dev" {
		t.Errorf("conflicts = %+v", dec.Conflicts)
	}
	applied := tagger.appliedTags("i-conflict")
	for _, tag := range applied {
		if tag.Key == "environment" {
			t.Error("existing tag value must never be overwritten")
		}
	}
	if len(applied) != 1 || applied[0].Key != "createdby" {
		t.Errorf("applied = %v, want only createdby", applied)
	}
}

func TestConflictOnlyResourceReportedNotRetried(t *testing.T) {
	// All desired tags exist but environment differs: nothing can be applied,
	// the conflict is reported and the message is consumed.
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-only-conflict", Region: "us-east-1", Account: "111111111111",
		Existing: []aws.Tag{
			{Key: "environment", Value: "staging"},
			{Key: "managedby", Value: "tag-compliance-pipeline"},
			{Key: "createdby", Value: "assumed-role/AppDeployer"},
		},
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if retry {
		t.Error("conflict-only message must be consumed, not retried")
	}
	if result.Decision != ActionConflict {
		t.Errorf("Decision = %q, want conflict", result.Decision)
	}
	if tagger.calls != 0 {
		t.Errorf("conflict-only resource must not be tagged, calls = %d", tagger.calls)
	}
	if len(result.Resources[0].Conflicts) != 1 {
		t.Errorf("conflicts = %+v", result.Resources[0].Conflicts)
	}
}

func TestAlreadyCompliantSkipped(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-ok", Region: "us-east-1", Account: "111111111111",
		Existing: []aws.Tag{
			{Key: "environment", Value: "dev"},
			{Key: "managedby", Value: "tag-compliance-pipeline"},
			{Key: "createdby", Value: "assumed-role/AppDeployer"},
		},
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, _ := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if result.Decision != ActionSkip {
		t.Errorf("Decision = %q, want skip", result.Decision)
	}
	if tagger.calls != 0 {
		t.Errorf("compliant resource must not be tagged, calls = %d", tagger.calls)
	}
}

func TestASGManagedInstanceSkipped(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-asg", Region: "us-east-1", Account: "111111111111",
		Existing: []aws.Tag{
			{Key: "aws:autoscaling:groupName", Value: "web-asg"},
			{Key: "Name", Value: "web"},
		},
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, _ := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if result.Decision != ActionSkip {
		t.Errorf("Decision = %q, want skip", result.Decision)
	}
	if !contains(result.Resources[0].Reason, "Auto Scaling") {
		t.Errorf("reason = %q", result.Resources[0].Reason)
	}
	if tagger.calls != 0 {
		t.Error("ASG-managed resource must not be tagged")
	}
}

func TestASGManagedAmongMixedBatch(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{
		{Service: "ec2", ID: "i-asg", Region: "us-east-1", Account: "111111111111",
			Existing: []aws.Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}}},
		{Service: "ec2", ID: "i-plain", Region: "us-east-1", Account: "111111111111"},
	}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	result, _ := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if result.Decision != ActionApply {
		t.Errorf("Decision = %q, want apply (plain instance)", result.Decision)
	}
	if len(result.Resources) != 2 {
		t.Fatalf("resources = %+v", result.Resources)
	}
	if tagger.calls != 1 {
		t.Errorf("only the plain instance should be tagged, calls = %d", tagger.calls)
	}
}

// ---------------------------------------------------------------------------
// error handling
// ---------------------------------------------------------------------------

func TestMalformedMessageNotRetried(t *testing.T) {
	eng := newEngine(t, testConfig(t), &fakeLister{}, newFakeTagger())

	result, retry := eng.Handle(context.Background(), loadFixture(t, "malformed_message.txt"))

	if retry {
		t.Error("malformed messages must not be retried")
	}
	if result.Decision != ActionSkip {
		t.Errorf("Decision = %q", result.Decision)
	}
}

func TestMissingDetailNotRetried(t *testing.T) {
	eng := newEngine(t, testConfig(t), &fakeLister{}, newFakeTagger())
	if _, retry := eng.Handle(context.Background(), loadFixture(t, "missing_detail.json")); retry {
		t.Error("envelope without detail must not be retried")
	}
}

func TestErrorResponseEventSkipped(t *testing.T) {
	// CloudTrail events with errorCode describe failed API calls; there is no
	// created resource to tag.
	lister := &fakeLister{}
	eng := newEngine(t, testConfig(t), lister, newFakeTagger())

	result, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_error.json"))

	if retry {
		t.Error("error event must not be retried")
	}
	if result.Decision != ActionSkip {
		t.Errorf("Decision = %q", result.Decision)
	}
	if lister.calls != 0 {
		t.Error("failed API call should not trigger discovery")
	}
}

func TestUnmappedAccountSkipped(t *testing.T) {
	lister := &fakeLister{}
	eng := newEngine(t, testConfig(t), lister, newFakeTagger())

	body := []byte(`{
		"id": "evt-x",
		"detail-type": "AWS API Call via CloudTrail",
		"account": "999999999999",
		"region": "us-east-1",
		"detail": {
			"eventName": "RunInstances",
			"awsRegion": "us-east-1",
			"eventID": "evt-x-id",
			"userIdentity": {"type": "IAMUser", "arn": "arn:aws:iam::999999999999:user/x", "accountId": "999999999999"},
			"responseElements": {"instancesSet": {"items": [{"instanceId": "i-x"}]}},
			"recipientAccountId": "999999999999"
		}
	}`)
	result, retry := eng.Handle(context.Background(), body)

	if retry {
		t.Error("unmapped account must not be retried")
	}
	if result.Decision != ActionSkip {
		t.Errorf("Decision = %q", result.Decision)
	}
	if lister.calls != 0 {
		t.Error("unmapped account must not trigger discovery")
	}
}

func TestMissingResourceSkippedNotRetried(t *testing.T) {
	// Resource deleted between API call and pipeline processing.
	lister := &fakeLister{refs: nil}
	eng := newEngine(t, testConfigEnforce(t), lister, newFakeTagger())

	result, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if retry {
		t.Error("missing resource must not be retried")
	}
	if result.Decision != ActionSkip {
		t.Errorf("Decision = %q", result.Decision)
	}
}

func TestDiscoveryNotFoundIsPermanent(t *testing.T) {
	lister := &fakeLister{err: notFoundErr()}
	eng := newEngine(t, testConfigEnforce(t), lister, newFakeTagger())

	_, retry := eng.Handle(context.Background(), loadFixture(t, "createvolume.json"))

	if retry {
		t.Error("NotFound during discovery must not be retried")
	}
}

func TestThrottlingRetriedThenSucceeds(t *testing.T) {
	// Fail the first two discovery calls with throttle, succeed on the third
	// (MaxRetries=2 gives attempts 1,2,3).
	flaky := &flakyLister{failFirst: 2, err: throttleErr{},
		refs: []aws.ResourceRef{{Service: "ec2", ID: "i-throttle", Region: "us-east-1", Account: "111111111111"}}}
	eng := newEngine(t, testConfigEnforce(t), flaky, newFakeTagger())

	result, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if retry {
		t.Error("eventual success must not be retryable")
	}
	if result.Decision != ActionApply {
		t.Errorf("Decision = %q", result.Decision)
	}
	if flaky.calls != 3 {
		t.Errorf("discovery calls = %d, want 3 (2 throttled + 1 success)", flaky.calls)
	}
}

type flakyLister struct {
	mu        sync.Mutex
	failFirst int
	err       error
	refs      []aws.ResourceRef
	calls     int32
}

func (f *flakyLister) ListCreatedResources(_ context.Context, _, _, _ string, _ map[string]any) ([]aws.ResourceRef, error) {
	n := atomic.AddInt32(&f.calls, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if int(n) <= f.failFirst {
		return nil, f.err
	}
	return f.refs, nil
}

func TestThrottlingExhaustedIsRetryable(t *testing.T) {
	lister := &flakyLister{failFirst: 100, err: throttleErr{}}
	eng := newEngine(t, testConfigEnforce(t), lister, newFakeTagger())

	_, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if !retry {
		t.Error("exhausted throttling must be reported retryable")
	}
	if lister.calls != 3 {
		t.Errorf("calls = %d, want MaxRetries+1 = 3", lister.calls)
	}
}

func TestTaggingThrottleMarksMessageRetryable(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-tag-throttle", Region: "us-east-1", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	tagger.err = throttleErr{}
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	_, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if !retry {
		t.Error("tagging throttle must make the message retryable")
	}
	if tagger.calls != 3 {
		t.Errorf("tagger calls = %d, want 3 attempts", tagger.calls)
	}
}

func TestPermanentTaggingFailureConsumed(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-perm", Region: "us-east-1", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	tagger.err = errors.New("AccessDenied: not authorized to tag")
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	_, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if retry {
		t.Error("permanent tagging failure must not be retried (would burn DLQ)")
	}
	if tagger.calls != 1 {
		t.Errorf("permanent failure must not retry, calls = %d", tagger.calls)
	}
}

func TestPartialResourceFailureRetriesWholeMessage(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{
		{Service: "ec2", ID: "i-good", Region: "us-east-1", Account: "111111111111"},
		{Service: "ec2", ID: "i-bad", Region: "us-east-1", Account: "111111111111"},
	}}
	tagger := newFakeTagger()
	tagger.failIDs["i-bad"] = throttleErr{}
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	_, retry := eng.Handle(context.Background(), loadFixture(t, "runinstances_single.json"))

	if !retry {
		t.Error("partial throttle failure must retry the message")
	}
	// The good resource was tagged; on redelivery it will be seen as already
	// compliant and skipped (idempotent re-processing).
	if len(tagger.appliedTags("i-good")) == 0 {
		t.Error("good resource should have been tagged before the failure")
	}
}

// ---------------------------------------------------------------------------
// duplicates and concurrency
// ---------------------------------------------------------------------------

func TestDuplicateDeliverySuppressed(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-dup", Region: "us-east-1", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	body := loadFixture(t, "runinstances_single.json")
	first, _ := eng.Handle(context.Background(), body)
	second, _ := eng.Handle(context.Background(), body)

	if first.Decision != ActionApply {
		t.Errorf("first = %q", first.Decision)
	}
	if second.Decision != ActionSkip {
		t.Errorf("second delivery = %q, want skip", second.Decision)
	}
	if tagger.calls != 1 {
		t.Errorf("tagger calls = %d, want 1 (duplicate suppressed)", tagger.calls)
	}
}

func TestFailedMessageNotMarkedDeduped(t *testing.T) {
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-retry", Region: "us-east-1", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	tagger.err = throttleErr{}
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	body := loadFixture(t, "runinstances_single.json")
	eng.Handle(context.Background(), body) // fails with throttle

	// Recovery: tagging now works; redelivery must process, not skip.
	tagger.mu.Lock()
	tagger.err = nil
	tagger.mu.Unlock()

	second, retry := eng.Handle(context.Background(), body)
	if retry {
		t.Error("redelivery after recovery should succeed")
	}
	if second.Decision != ActionApply {
		t.Errorf("redelivery = %q, want apply", second.Decision)
	}
}

// TestConcurrentDuplicateDelivery fires many goroutines at the same event at
// once and asserts the tagger is invoked exactly once per resource. Run with
// -race to catch check-then-mark races.
func TestConcurrentDuplicateDelivery(t *testing.T) {
	const goroutines = 16
	lister := &fakeLister{refs: []aws.ResourceRef{{
		Service: "ec2", ID: "i-concurrent", Region: "us-east-1", Account: "111111111111",
	}}}
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t), lister, tagger)

	body := loadFixture(t, "runinstances_single.json")
	var wg sync.WaitGroup
	var applies int32
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result, _ := eng.Handle(context.Background(), body)
			if result.Decision == ActionApply {
				atomic.AddInt32(&applies, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := atomic.LoadInt32(&applies); got != 1 {
		t.Errorf("apply decisions = %d, want exactly 1", got)
	}
	if tagger.calls != 1 {
		t.Errorf("tagger calls = %d, want 1", tagger.calls)
	}
	if lister.calls != 1 {
		t.Errorf("lister calls = %d, want 1 (serialized by flight lock)", lister.calls)
	}
}

// TestConcurrentDistinctEvents checks the engine handles a batch of distinct
// events concurrently without cross-talk.
func TestConcurrentDistinctEvents(t *testing.T) {
	const n = 10
	tagger := newFakeTagger()
	eng := newEngine(t, testConfigEnforce(t),
		&multiResourceLister{}, tagger)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Appendf(nil, `{
				"id": "evt-%d",
				"detail-type": "AWS API Call via CloudTrail",
				"account": "111111111111",
				"region": "us-east-1",
				"detail": {
					"eventName": "RunInstances",
					"awsRegion": "us-east-1",
					"eventID": "evt-%d",
					"userIdentity": {"type": "IAMUser", "arn": "arn:aws:iam::111111111111:user/u%d", "accountId": "111111111111"},
					"responseElements": {"instancesSet": {"items": [{"instanceId": "i-%d"}]}},
					"recipientAccountId": "111111111111"
				}
			}`, i, i, i, i)
			result, retry := eng.Handle(context.Background(), body)
			if retry {
				t.Errorf("event %d: unexpected retry", i)
			}
			if result.Decision != ActionApply {
				t.Errorf("event %d: decision = %q", i, result.Decision)
			}
		}(i)
	}
	wg.Wait()

	if len(tagger.applied) != n {
		t.Errorf("tagged resources = %d, want %d", len(tagger.applied), n)
	}
}

// multiResourceLister returns one instance whose ID encodes the request index.
type multiResourceLister struct{}

func (multiResourceLister) ListCreatedResources(_ context.Context, _, _, _ string, responseElements map[string]any) ([]aws.ResourceRef, error) {
	// Derive the instance ID from the eventID stashed by the caller is not
	// possible here; instead return the IDs referenced in the fixture-free
	// inline bodies used by the test (parsed upstream). For simplicity we
	// extract from responseElements via the same helper the EC2 lister uses.
	ids := extractIDsForTest(responseElements)
	refs := make([]aws.ResourceRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, aws.ResourceRef{Service: "ec2", ID: id, Region: "us-east-1", Account: "111111111111"})
	}
	return refs, nil
}

func extractIDsForTest(responseElements map[string]any) []string {
	set, _ := responseElements["instancesSet"].(map[string]any)
	items, _ := set["items"].([]any)
	var ids []string
	for _, item := range items {
		m, _ := item.(map[string]any)
		if id, _ := m["instanceId"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

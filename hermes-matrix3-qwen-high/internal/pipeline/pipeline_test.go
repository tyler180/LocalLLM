package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"github.com/example/tag-compliance-pipeline/internal/policy"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

// fakeEC2 implements awsapi.EC2API with injectable behavior.
type fakeEC2 struct {
	mu          sync.Mutex
	describeErr error
	createErr   error
	// describeTags, when set, computes per-resource tags for DescribeTags.
	describeTags func(ids []string) (map[string][]awsapi.Tag, error)
	// beforeDescribe, when set, runs before each DescribeTags (used to
	// observe concurrency).
	beforeDescribe func()
	created        [][]awsapi.Tag
	describeCalls  int64
	createCalls    int64
}

func (f *fakeEC2) DescribeTags(_ context.Context, ids []string) ([]awsapi.Tag, map[string][]awsapi.Tag, error) {
	atomic.AddInt64(&f.describeCalls, 1)
	if f.beforeDescribe != nil {
		f.beforeDescribe()
	}
	if f.describeErr != nil {
		return nil, nil, f.describeErr
	}
	if f.describeTags != nil {
		per, err := f.describeTags(ids)
		if err != nil {
			return nil, nil, err
		}
		return nil, per, nil
	}
	return nil, map[string][]awsapi.Tag{}, nil
}

func (f *fakeEC2) CreateTags(_ context.Context, _ []string, tags []awsapi.Tag) error {
	atomic.AddInt64(&f.createCalls, 1)
	f.mu.Lock()
	f.created = append(f.created, tags)
	f.mu.Unlock()
	return f.createErr
}

// throttleEC2 fails the first failFirst CreateTags calls with throttling,
// then delegates to the wrapped fake.
type throttleEC2 struct {
	inner     *fakeEC2
	failFirst int32
	attempts  int32
}

func (f *throttleEC2) DescribeTags(ctx context.Context, ids []string) ([]awsapi.Tag, map[string][]awsapi.Tag, error) {
	return f.inner.DescribeTags(ctx, ids)
}

func (f *throttleEC2) CreateTags(ctx context.Context, ids []string, tags []awsapi.Tag) error {
	n := atomic.AddInt32(&f.attempts, 1)
	if n <= f.failFirst {
		return fmt.Errorf("%w: ThrottlingException: rate exceeded", awsapi.ErrThrottling)
	}
	return f.inner.CreateTags(ctx, ids, tags)
}

// fakeRDS implements awsapi.RDSAPI.
type fakeRDS struct {
	mu      sync.Mutex
	listErr error
	addErr  error
	tags    map[string][]awsapi.Tag
	added   []awsapi.Tag
}

func (f *fakeRDS) ListTags(_ context.Context, arn string) ([]awsapi.Tag, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tags[arn], nil
}

func (f *fakeRDS) AddTags(_ context.Context, _ string, tags []awsapi.Tag) error {
	f.mu.Lock()
	f.added = append(f.added, tags...)
	f.mu.Unlock()
	return f.addErr
}

// fakeProvider implements pipeline.ClientProvider. Each EC2/RDS call can be
// overridden per test via the ec2/rds fields; by default it serves fakes.
type fakeProvider struct {
	ec2 awsapi.EC2API
	rds awsapi.RDSAPI
}

func (p *fakeProvider) EC2(_ context.Context, _, _ string) (awsapi.EC2API, error) {
	if p.ec2 == nil {
		return &fakeEC2{}, nil
	}
	return p.ec2, nil
}

func (p *fakeProvider) RDS(_ context.Context, _, _ string) (awsapi.RDSAPI, error) {
	if p.rds == nil {
		return &fakeRDS{tags: map[string][]awsapi.Tag{}}, nil
	}
	return p.rds, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "events", "testdata", name))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	return string(data)
}

func testPolicy(t *testing.T) policy.Config {
	t.Helper()
	doc := `{
	  "pipeline_account_id": "111111111111",
	  "dry_run": false,
	  "default_managed_by": "tag-compliance-pipeline",
	  "account_mappings": {
	    "111111111111": {"environment": "dev"},
	    "222222222222": {"environment": "qa"},
	    "333333333333": {"environment": "prod", "role_arn": "arn:aws:iam::333333333333:role/TagComplianceRole"}
	  },
	  "cross_account_role_arns": ["arn:aws:iam::*:role/TagComplianceRole"]
	}`
	cfg, err := policy.ParseConfig([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newTestHandler(t *testing.T, prov ClientProvider, opts Options) *Handler {
	t.Helper()
	ev := policy.NewEvaluator(testPolicy(t))
	return New(ev, prov, nil, opts)
}

func noSleep(ctx context.Context, d time.Duration) error { return nil }

func byMessageID(results []ItemResult) map[string]ItemResult {
	m := make(map[string]ItemResult, len(results))
	for _, r := range results {
		m[r.MessageID] = r
	}
	return m
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestProcessBatchTagsInstancesAndVolume(t *testing.T) {
	ec2 := &fakeEC2{describeTags: func(ids []string) (map[string][]awsapi.Tag, error) {
		per := map[string][]awsapi.Tag{}
		// First instance already carries a matching environment tag.
		if len(ids) > 0 && ids[0] == "i-0123456789abcdef0" {
			per[ids[0]] = []awsapi.Tag{{Key: "environment", Value: "dev"}}
		}
		return per, nil
	}}
	prov := &fakeProvider{ec2: ec2, rds: &fakeRDS{tags: map[string][]awsapi.Tag{}}}
	h := newTestHandler(t, prov, Options{MaxConcurrency: 5})

	batch := []SQSMessage{
		{MessageID: "m1", Body: loadFixture(t, "run_instances.json")},
		{MessageID: "m2", Body: loadFixture(t, "create_volume.json")},
	}
	results := h.ProcessBatch(context.Background(), batch)
	if len(results) != 2 {
		t.Fatalf("results = %d", len(results))
	}
	for _, r := range results {
		if !r.Success {
			t.Errorf("message %s failed: %v", r.MessageID, r.Err)
		}
	}
	if ec2.createCalls == 0 {
		t.Fatal("expected CreateTags calls")
	}
	totalTags := 0
	ec2.mu.Lock()
	for _, tags := range ec2.created {
		totalTags += len(tags)
	}
	ec2.mu.Unlock()
	// instance1: createdby+managedby (environment preserved) = 2
	// instance2: environment+createdby+managedby = 3
	// volume: environment+createdby+managedby(Name requested? managedby=requested) ->
	//   volume requests managedby=manual -> managedby preserved-as-create? no:
	//   requested managedby -> desired managedby=manual, missing -> create.
	//   + environment + createdby = 3
	if totalTags < 8 {
		t.Errorf("expected at least 8 tags created, got %d", totalTags)
	}
}

func TestProcessBatchRDS(t *testing.T) {
	rds := &fakeRDS{tags: map[string][]awsapi.Tag{}}
	prov := &fakeProvider{rds: rds}
	h := newTestHandler(t, prov, Options{})
	batch := []SQSMessage{{MessageID: "rds1", Body: loadFixture(t, "create_db_instance.json")}}
	results := h.ProcessBatch(context.Background(), batch)
	if !results[0].Success {
		t.Fatalf("failed: %v", results[0].Err)
	}
	got := map[string]string{}
	rds.mu.Lock()
	for _, tag := range rds.added {
		got[tag.Key] = tag.Value
	}
	rds.mu.Unlock()
	if got["environment"] != "prod" {
		t.Errorf("environment = %q", got["environment"])
	}
	if got["createdby"] != "assumed-role/CIRole/ci-session" {
		t.Errorf("createdby = %q", got["createdby"])
	}
	if got["managedby"] != "ci-pipeline" {
		t.Errorf("managedby = %q", got["managedby"])
	}
}

func TestProcessBatchSkipsASGManaged(t *testing.T) {
	ec2 := &fakeEC2{}
	prov := &fakeProvider{ec2: ec2}
	h := newTestHandler(t, prov, Options{})
	batch := []SQSMessage{{MessageID: "asg1", Body: loadFixture(t, "run_instances_asg.json")}}
	results := h.ProcessBatch(context.Background(), batch)
	if !results[0].Success {
		t.Fatalf("failed: %v", results[0].Err)
	}
	if ec2.createCalls != 0 {
		t.Errorf("ASG-managed instance must not be tagged: %d CreateTags calls", ec2.createCalls)
	}
	if len(results[0].Resources) != 1 || results[0].Resources[0].Action != "skipped" {
		t.Errorf("expected skipped outcome, got %+v", results[0].Resources)
	}
}

func TestProcessBatchMixedSuccessAndFailure(t *testing.T) {
	prov := &fakeProvider{
		ec2: &fakeEC2{createErr: errors.New("AccessDenied: not authorized")},
		rds: &fakeRDS{tags: map[string][]awsapi.Tag{}},
	}
	h := newTestHandler(t, prov, Options{})
	batch := []SQSMessage{
		{MessageID: "fail-ec2", Body: loadFixture(t, "create_volume.json")}, // EC2 write denied
		{MessageID: "ok-rds", Body: loadFixture(t, "create_db_instance.json")},
		{MessageID: "bad-json", Body: `{`},
	}
	results := h.ProcessBatch(context.Background(), batch)
	byID := byMessageID(results)
	if len(byID) != 3 {
		t.Fatalf("results = %d", len(results))
	}
	if byID["fail-ec2"].Success {
		t.Error("EC2 failure should fail the item")
	}
	if byID["fail-ec2"].Retryable {
		t.Error("AccessDenied is permanent, not retryable")
	}
	if !byID["ok-rds"].Success {
		t.Errorf("RDS message should succeed independently: %v", byID["ok-rds"].Err)
	}
	if byID["bad-json"].Success {
		t.Error("malformed should fail")
	}
	if byID["bad-json"].Retryable {
		t.Error("malformed is permanent, not retryable")
	}
}

func TestProcessBatchUnsupportedEventSucceeds(t *testing.T) {
	prov := &fakeProvider{}
	h := newTestHandler(t, prov, Options{})
	batch := []SQSMessage{{
		MessageID: "unsupported",
		Body:      `{"id":"x","detail":{"eventName":"DescribeInstances","eventSource":"ec2.amazonaws.com"}}`,
	}}
	results := h.ProcessBatch(context.Background(), batch)
	if !results[0].Success || results[0].SkipReason != "unsupported_event" {
		t.Errorf("unsupported event should succeed+skip: %+v", results[0])
	}
}

func TestProcessBatchDuplicateDeliverySuppressed(t *testing.T) {
	ec2 := &fakeEC2{}
	prov := &fakeProvider{ec2: ec2}
	h := newTestHandler(t, prov, Options{})
	body := loadFixture(t, "create_volume.json")
	batch := []SQSMessage{
		{MessageID: "dup", Body: body},
		{MessageID: "dup", Body: body}, // redelivery of the same message
	}
	results := h.ProcessBatch(context.Background(), batch)
	if len(results) != 2 {
		t.Fatalf("results = %d", len(results))
	}
	for _, r := range results {
		if !r.Success {
			t.Fatalf("duplicate batch should succeed: %v", r.Err)
		}
	}
	if ec2.createCalls != 1 {
		t.Errorf("expected exactly 1 CreateTags call, got %d", ec2.createCalls)
	}
}

func TestProcessBatchConcurrentDuplicateDelivery(t *testing.T) {
	// The same message delivered 20 times concurrently: exactly one worker
	// does the work; the rest are suppressed as duplicates. Run repeatedly
	// to shake out races in the dedupe map.
	for iteration := 0; iteration < 20; iteration++ {
		ec2 := &fakeEC2{}
		prov := &fakeProvider{ec2: ec2}
		h := newTestHandler(t, prov, Options{MaxConcurrency: 5})
		body := loadFixture(t, "create_volume.json")
		batch := make([]SQSMessage, 20)
		for i := range batch {
			batch[i] = SQSMessage{MessageID: "same-id", Body: body}
		}
		results := h.ProcessBatch(context.Background(), batch)
		if len(results) != 20 {
			t.Fatalf("iteration %d: results = %d", iteration, len(results))
		}
		successes, duplicates := 0, 0
		for _, r := range results {
			if !r.Success {
				t.Fatalf("iteration %d: all deliveries should succeed: %v", iteration, r.Err)
			}
			if r.SkipReason == "duplicate" {
				duplicates++
			} else {
				successes++
			}
		}
		if successes != 1 || duplicates != 19 {
			t.Fatalf("iteration %d: successes=%d duplicates=%d, want 1/19", iteration, successes, duplicates)
		}
		if ec2.createCalls != 1 {
			t.Fatalf("iteration %d: expected exactly 1 CreateTags call, got %d", iteration, ec2.createCalls)
		}
	}
}

func TestProcessBatchThrottlingRetriedThenSucceeds(t *testing.T) {
	tf := &throttleEC2{inner: &fakeEC2{}, failFirst: 2}
	prov := &fakeProvider{ec2: tf}
	h := newTestHandler(t, prov, Options{
		BaseBackoff: time.Millisecond,
		MaxBackoff:  2 * time.Millisecond,
		Sleep:       noSleep,
	})
	batch := []SQSMessage{{MessageID: "throttle", Body: loadFixture(t, "create_volume.json")}}
	results := h.ProcessBatch(context.Background(), batch)
	if !results[0].Success {
		t.Fatalf("throttled write should succeed after retries: %v", results[0].Err)
	}
	if got := atomic.LoadInt32(&tf.attempts); got != 3 {
		t.Errorf("attempts = %d, want 3 (2 throttled + 1 success)", got)
	}
}

func TestProcessBatchThrottlingExhaustsAndFailsRetryable(t *testing.T) {
	tf := &throttleEC2{inner: &fakeEC2{}, failFirst: 100}
	prov := &fakeProvider{ec2: tf}
	h := newTestHandler(t, prov, Options{
		BaseBackoff: time.Millisecond,
		Sleep:       noSleep,
	})
	batch := []SQSMessage{{MessageID: "doomed", Body: loadFixture(t, "create_volume.json")}}
	results := h.ProcessBatch(context.Background(), batch)
	if results[0].Success {
		t.Fatal("expected failure after retry exhaustion")
	}
	if !results[0].Retryable {
		t.Error("throttling exhaustion must be retryable")
	}
	if got := atomic.LoadInt32(&tf.attempts); got != int32(maxWriteAttempts) {
		t.Errorf("attempts = %d, want %d", got, maxWriteAttempts)
	}
}

func TestProcessBatchMissingResourceIsPermanent(t *testing.T) {
	prov := &fakeProvider{
		ec2: &fakeEC2{describeErr: fmt.Errorf("%w: InvalidVolume.NotFound", awsapi.ErrResourceNotFound)},
	}
	h := newTestHandler(t, prov, Options{})
	batch := []SQSMessage{{MessageID: "gone", Body: loadFixture(t, "create_volume.json")}}
	results := h.ProcessBatch(context.Background(), batch)
	if results[0].Success {
		t.Fatal("missing resource should fail the item")
	}
	if results[0].Retryable {
		t.Error("missing resource must not be retried")
	}
}

func TestProcessBatchConcurrencyBounded(t *testing.T) {
	// 12 messages, each blocked in DescribeTags until released; observe
	// that at most MaxConcurrency run at once.
	var inFlight, maxInFlight int64
	release := make(chan struct{})
	ec2 := &fakeEC2{
		describeTags: func(ids []string) (map[string][]awsapi.Tag, error) {
			return map[string][]awsapi.Tag{}, nil
		},
		beforeDescribe: func() {
			cur := atomic.AddInt64(&inFlight, 1)
			for {
				m := atomic.LoadInt64(&maxInFlight)
				if cur <= m || atomic.CompareAndSwapInt64(&maxInFlight, m, cur) {
					break
				}
			}
			<-release
			atomic.AddInt64(&inFlight, -1)
		},
	}
	prov := &fakeProvider{ec2: ec2}
	h := newTestHandler(t, prov, Options{MaxConcurrency: 5})

	batch := make([]SQSMessage, 12)
	for i := range batch {
		batch[i] = SQSMessage{MessageID: fmt.Sprintf("c-%d", i), Body: loadFixture(t, "create_volume.json")}
	}
	done := make(chan []ItemResult)
	go func() { done <- h.ProcessBatch(context.Background(), batch) }()

	// Wait until 5 workers are inside DescribeTags, then release them all.
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt64(&inFlight) < 5 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(release)
	results := <-done

	if len(results) != 12 {
		t.Fatalf("results = %d", len(results))
	}
	for _, r := range results {
		if !r.Success {
			t.Errorf("message %s failed: %v", r.MessageID, r.Err)
		}
	}
	if got := atomic.LoadInt64(&maxInFlight); got > 5 {
		t.Errorf("max in-flight = %d, want <= 5", got)
	}
}

func TestProcessBatchCancellation(t *testing.T) {
	prov := &fakeProvider{ec2: &fakeEC2{}}
	h := newTestHandler(t, prov, Options{MaxConcurrency: 2})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled before processing starts

	batch := []SQSMessage{
		{MessageID: "a", Body: loadFixture(t, "create_volume.json")},
		{MessageID: "b", Body: loadFixture(t, "create_volume.json")},
	}
	results := h.ProcessBatch(ctx, batch)
	if len(results) != 2 {
		t.Fatalf("results = %d", len(results))
	}
	for _, r := range results {
		if r.Success {
			t.Error("cancelled batch must not succeed")
		}
		if !r.Retryable {
			t.Errorf("cancellation failures must be retryable: %+v", r)
		}
	}
}

func TestDryRunDoesNotWrite(t *testing.T) {
	cfg := testPolicy(t)
	dry := true
	cfg.DryRun = &dry
	ec2 := &fakeEC2{}
	prov := &fakeProvider{ec2: ec2}
	h := New(policy.NewEvaluator(cfg), prov, nil, Options{})
	batch := []SQSMessage{{MessageID: "dry", Body: loadFixture(t, "create_volume.json")}}
	results := h.ProcessBatch(context.Background(), batch)
	if !results[0].Success {
		t.Fatalf("dry run should succeed: %v", results[0].Err)
	}
	if ec2.createCalls != 0 {
		t.Errorf("dry run must not write tags: %d CreateTags calls", ec2.createCalls)
	}
	if len(results[0].Resources) != 1 || results[0].Resources[0].Action != "planned" {
		t.Errorf("expected planned outcome, got %+v", results[0].Resources)
	}
}

func TestUnmappedAccountIsNotTagged(t *testing.T) {
	ec2 := &fakeEC2{}
	prov := &fakeProvider{ec2: ec2}
	h := newTestHandler(t, prov, Options{})
	// run_instances fixture is account 111111111111 (mapped). Build a
	// variant for an unmapped account by rewriting the account fields.
	body := loadFixture(t, "create_volume.json") // account 222222222222 (qa, mapped)
	body = strings.ReplaceAll(body, "222222222222", "888888888888")
	batch := []SQSMessage{{MessageID: "unmapped", Body: body}}
	results := h.ProcessBatch(context.Background(), batch)
	if !results[0].Success {
		t.Fatalf("unmapped account should succeed-with-skip: %v", results[0].Err)
	}
	if ec2.createCalls != 0 {
		t.Errorf("unmapped account must not be tagged: %d calls", ec2.createCalls)
	}
	if len(results[0].Resources) != 1 || results[0].Resources[0].Action != "skipped" {
		t.Errorf("expected skipped outcome, got %+v", results[0].Resources)
	}
}

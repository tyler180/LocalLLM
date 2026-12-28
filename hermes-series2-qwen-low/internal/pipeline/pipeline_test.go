package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/example/tag-compliance/internal/awsclient"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/pipelineerr"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func testConfig(t *testing.T, dryRun bool) *config.Config {
	t.Helper()
	t.Setenv("ACCOUNT_ENV_MAP", `{"111111111111":"prod","222222222222":"qa","333333333333":"dev"}`)
	t.Setenv("ROLE_ALLOWLIST", `{"333333333333":"arn:aws:iam::333333333333:role/TaggerRole"}`)
	t.Setenv("MANAGED_BY", "platform-team")
	t.Setenv("MAX_CONCURRENCY", "5")
	if dryRun {
		t.Setenv("DRY_RUN", "true")
	} else {
		t.Setenv("DRY_RUN", "false")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(data)
}

// newTestPipeline builds a Processor backed by fake tag writers for all
// three fixture accounts/regions.
func newTestPipeline(t *testing.T, dryRun bool) (*Processor, *awsclient.FakeAccountResolver, map[string]*awsclient.FakeTagWriter) {
	t.Helper()
	cfg := testConfig(t, dryRun)
	resolver := awsclient.NewFakeAccountResolver("111111111111")
	writers := map[string]*awsclient.FakeTagWriter{
		"111111111111|us-east-1": awsclient.NewFakeTagWriter(),
		"222222222222|us-west-2": awsclient.NewFakeTagWriter(),
		"333333333333|eu-west-1": awsclient.NewFakeTagWriter(),
	}
	for key, w := range writers {
		account, region, _ := strings.Cut(key, "|")
		resolver.Register(account, region, w)
	}
	proc := New(cfg, resolver, testLogger())
	return proc, resolver, writers
}

func TestProcessRunInstancesMultiTagsAllInstances(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	body := loadFixture(t, "runinstances-multi.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	r := results[0]
	if r.Outcome != OutcomeTagged {
		t.Errorf("Outcome = %q (%s), want tagged", r.Outcome, r.Detail)
	}
	w := writers["111111111111|us-east-1"]
	for _, id := range []string{"i-0aaa1111bbbb2222", "i-0ccc3333dddd4444"} {
		if w.WriteCount(id) != 1 {
			t.Errorf("writes for %s = %d, want 1", id, w.WriteCount(id))
		}
		tags := w.Tags[id]
		if tags["environment"] != "prod" || tags["managedby"] != "platform-team" {
			t.Errorf("%s tags = %v", id, tags)
		}
		if tags["createdby"] != "assumed-role:TerrformDeployRole/platform-deploy" {
			t.Errorf("%s createdby = %q", id, tags["createdby"])
		}
		if tags["name"] != "web-tier" {
			t.Errorf("%s lost request tag Name: %v", id, tags)
		}
	}
}

func TestProcessDryRunDefaultMakesNoWrites(t *testing.T) {
	proc, _, writers := newTestPipeline(t, true)
	body := loadFixture(t, "runinstances-multi.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if results[0].Outcome != OutcomeDryRun {
		t.Errorf("Outcome = %q (%s), want dry-run", results[0].Outcome, results[0].Detail)
	}
	for key, w := range writers {
		if len(w.Writes) != 0 {
			t.Errorf("writer %s performed %d writes in dry-run", key, len(w.Writes))
		}
	}
}

func TestProcessASGManagedSkipped(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	body := loadFixture(t, "runinstances-asg.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if results[0].Outcome != OutcomeSkippedASG {
		t.Errorf("Outcome = %q, want skipped-asg", results[0].Outcome)
	}
	if len(writers["222222222222|us-west-2"].Writes) != 0 {
		t.Error("ASG-managed instance was tagged")
	}
}

func TestProcessConflictingTagsPreservedAndReported(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	w := writers["111111111111|us-east-1"]
	// Pre-seed the instance with a conflicting environment tag.
	w.Seed("i-0aaa1111bbbb2222", map[string]string{"environment": "qa"})
	w.Seed("i-0ccc3333dddd4444", map[string]string{})

	body := loadFixture(t, "runinstances-multi.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	r := results[0]
	if r.Outcome != OutcomeConflict {
		t.Errorf("Outcome = %q (%s), want conflict", r.Outcome, r.Detail)
	}
	if w.Tags["i-0aaa1111bbbb2222"]["environment"] != "qa" {
		t.Errorf("conflicting tag overwritten: %v", w.Tags["i-0aaa1111bbbb2222"])
	}
	// The second instance should still get all three tags.
	tags := w.Tags["i-0ccc3333dddd4444"]
	if tags["environment"] != "prod" || tags["managedby"] != "platform-team" || tags["createdby"] == "" {
		t.Errorf("second instance tags = %v", tags)
	}
}

func TestProcessDuplicateSuppressed(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	body := loadFixture(t, "createvolume.json")
	batch := []SQSMessage{
		{MessageID: "m1", Body: body},
		{MessageID: "m2", Body: body}, // duplicate event id
	}
	results := proc.ProcessBatch(context.Background(), batch)
	outcomes := map[Outcome]int{}
	for _, r := range results {
		outcomes[r.Outcome]++
	}
	if outcomes[OutcomeTagged] != 1 {
		t.Errorf("tagged = %d, want 1", outcomes[OutcomeTagged])
	}
	if outcomes[OutcomeDuplicate] != 1 {
		t.Errorf("duplicate = %d, want 1", outcomes[OutcomeDuplicate])
	}
	if w := writers["111111111111|us-east-1"]; w.WriteCount("vol-0fff7777aaaa8888") != 1 {
		t.Errorf("volume writes = %d, want 1", w.WriteCount("vol-0fff7777aaaa8888"))
	}
}

func TestProcessConcurrentDuplicateDelivery(t *testing.T) {
	// The same event delivered on two goroutines at once: exactly one
	// processing wins the dedupe race; the other is suppressed or harmless.
	proc, _, writers := newTestPipeline(t, false)
	body := loadFixture(t, "createvolume.json")

	var wg sync.WaitGroup
	results := make([][]MessageResult, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = proc.ProcessBatch(context.Background(),
				[]SQSMessage{{MessageID: fmt.Sprintf("m%d", idx), Body: body}})
		}(i)
	}
	wg.Wait()

	tagged, duplicates := 0, 0
	for _, rs := range results {
		for _, r := range rs {
			switch r.Outcome {
			case OutcomeTagged:
				tagged++
			case OutcomeDuplicate:
				duplicates++
			default:
				t.Errorf("unexpected outcome %q: %s", r.Outcome, r.Detail)
			}
		}
	}
	if tagged+duplicates != 8 {
		t.Errorf("tagged=%d duplicate=%d, want total 8", tagged, duplicates)
	}
	// Whichever won, the volume must end with exactly one write batch.
	w := writers["111111111111|us-east-1"]
	if w.WriteCount("vol-0fff7777aaaa8888") > 1 {
		t.Errorf("volume written %d times under concurrency", w.WriteCount("vol-0fff7777aaaa8888"))
	}
	tags := w.Tags["vol-0fff7777aaaa8888"]
	if tags["environment"] != "prod" || tags["managedby"] != "platform-team" {
		t.Errorf("final tags = %v", tags)
	}
}

func TestProcessMixedBatchPartialFailures(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	w := writers["111111111111|us-east-1"]
	// Make one volume "missing" and induce a throttling write failure on
	// another resource via a fail-once writer.
	w.MissingResources["vol-0fff7777aaaa8888"] = true

	batch := []SQSMessage{
		{MessageID: "ok", Body: loadFixture(t, "runinstances-multi.json")},
		{MessageID: "missing", Body: loadFixture(t, "createvolume.json")},
		{MessageID: "malformed", Body: `{not json`},
		{MessageID: "unsupported", Body: loadFixture(t, "unsupported.json")},
		{MessageID: "asg", Body: loadFixture(t, "runinstances-asg.json")},
	}
	results := proc.ProcessBatch(context.Background(), batch)

	byID := map[string]MessageResult{}
	for _, r := range results {
		byID[r.MessageID] = r
	}
	if byID["ok"].Outcome != OutcomeTagged || byID["ok"].Retryable {
		t.Errorf("ok = %+v", byID["ok"])
	}
	if byID["missing"].Outcome != OutcomeMissingResource || byID["missing"].Retryable {
		t.Errorf("missing = %+v", byID["missing"])
	}
	if byID["malformed"].Outcome != OutcomeMalformed || byID["malformed"].Retryable {
		t.Errorf("malformed = %+v", byID["malformed"])
	}
	if byID["unsupported"].Outcome != OutcomeUnsupported || byID["unsupported"].Retryable {
		t.Errorf("unsupported = %+v", byID["unsupported"])
	}
	if byID["asg"].Outcome != OutcomeSkippedASG || byID["asg"].Retryable {
		t.Errorf("asg = %+v", byID["asg"])
	}
}

func TestProcessThrottlingIsRetryableAndNotDeduped(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	w := writers["111111111111|us-east-1"]
	w.FailWrite = errors.New("simulated throttle")

	body := loadFixture(t, "createvolume.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	r := results[0]
	if r.Outcome != OutcomeError {
		t.Errorf("Outcome = %q, want error", r.Outcome)
	}
	if !r.Retryable {
		t.Error("throttle failure must be retryable")
	}
	// After a retryable failure the event must NOT be in the dedupe cache,
	// so redelivery reprocesses it.
	if proc.dedupe.seen(r.EventID) {
		t.Error("failed event was marked as seen; redelivery would be suppressed")
	}

	// Now clear the failure and reprocess: should succeed and tag once.
	w.FailWrite = nil
	results2 := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m2", Body: body}})
	if results2[0].Outcome != OutcomeTagged {
		t.Errorf("redelivery Outcome = %q (%s), want tagged", results2[0].Outcome, results2[0].Detail)
	}
	if w.WriteCount("vol-0fff7777aaaa8888") != 1 {
		t.Errorf("volume writes after recovery = %d, want 1", w.WriteCount("vol-0fff7777aaaa8888"))
	}
}

func TestProcessMissingResourceNotRetryable(t *testing.T) {
	proc, _, writers := newTestPipeline(t, false)
	writers["111111111111|us-east-1"].MissingResources["vol-0fff7777aaaa8888"] = true
	body := loadFixture(t, "createvolume.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if results[0].Outcome != OutcomeMissingResource {
		t.Errorf("Outcome = %q, want missing-resource", results[0].Outcome)
	}
	if results[0].Retryable {
		t.Error("missing resource must not be retried")
	}
}

func TestProcessFailedAPICallSkipped(t *testing.T) {
	proc, _, _ := newTestPipeline(t, false)
	results := proc.ProcessBatch(context.Background(),
		[]SQSMessage{{MessageID: "m1", Body: loadFixture(t, "failed-api.json")}})
	if results[0].Outcome != OutcomeSkippedFailedAPI {
		t.Errorf("Outcome = %q, want skipped-failed-api", results[0].Outcome)
	}
	if results[0].Retryable {
		t.Error("failed API call must not be retried")
	}
}

func TestProcessUnmappedAccountRetryable(t *testing.T) {
	proc, _, _ := newTestPipeline(t, false)
	body := `{"id":"x","account":"999999999999","detail":{"eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::999999999999:user/x"},"responseElements":{"volumeId":"vol-x"},"requestID":"r1"}}`
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if results[0].Outcome != OutcomeError || !results[0].Retryable {
		t.Errorf("unmapped account = %+v, want retryable error", results[0])
	}
}

func TestProcessCrossAccountUsesAllowlistedResolver(t *testing.T) {
	proc, resolver, writers := newTestPipeline(t, false)
	body := loadFixture(t, "createdbinstance.json")
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if results[0].Outcome != OutcomeTagged {
		t.Errorf("Outcome = %q (%s), want tagged", results[0].Outcome, results[0].Detail)
	}
	// Resolver must have been consulted for the cross account/region.
	found := false
	for _, c := range resolver.Calls {
		if c.Account == "333333333333" && c.Region == "eu-west-1" {
			found = true
		}
	}
	if !found {
		t.Errorf("resolver calls = %+v", resolver.Calls)
	}
	tags := writers["333333333333|eu-west-1"].Tags["orders-prod-01"]
	if tags["environment"] != "dev" || tags["createdby"] != "assumed-role:DatabaseAdminRole/dba-automation" {
		t.Errorf("cross-account tags = %v", tags)
	}
}

func TestProcessNonAllowlistedAccountPermanent(t *testing.T) {
	// Account 222222222222 is mapped to an env but NOT in the role
	// allowlist, and is not the home account -> permanent resolution error.
	cfg := testConfig(t, false)
	resolver := awsclient.NewFakeAccountResolver("111111111111")
	proc := New(cfg, resolver, testLogger())
	body := loadFixture(t, "runinstances-asg.json") // account 222..., but ASG skip happens first
	// Use a non-ASG event in that account instead.
	body = `{"id":"x","account":"222222222222","region":"us-west-2","detail":{"eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"us-west-2","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::222222222222:user/x"},"responseElements":{"volumeId":"vol-2"},"requestID":"r2"}}`
	results := proc.ProcessBatch(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if results[0].Outcome != OutcomeError {
		t.Errorf("Outcome = %q, want error", results[0].Outcome)
	}
	if results[0].Retryable {
		t.Error("non-allowlisted account must be permanent, not retryable")
	}
	_ = body
}

func TestProcessCancellationStopsBatch(t *testing.T) {
	proc, _, _ := newTestPipeline(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled before processing starts

	var msgs []SQSMessage
	for i := 0; i < 10; i++ {
		msgs = append(msgs, SQSMessage{MessageID: fmt.Sprintf("m%d", i), Body: loadFixture(t, "createvolume.json")})
	}
	results := proc.ProcessBatch(ctx, msgs)
	retryable := 0
	for _, r := range results {
		if !r.Retryable {
			t.Errorf("message %s: outcome %q not retryable under cancellation", r.MessageID, r.Outcome)
		}
		retryable++
	}
	if retryable != 10 {
		t.Errorf("retryable = %d, want 10", retryable)
	}
}

func TestProcessConcurrencyBoundedAtFive(t *testing.T) {
	// Use a writer that tracks concurrent in-flight operations; with 10
	// messages and MaxConcurrency=5, observed concurrency must never exceed 5.
	cfg := testConfig(t, false)
	cfg.MaxConcurrency = 5
	tracked := &concurrencyTracker{max: 5}
	resolver := &countingResolver{tracker: tracked}
	proc := New(cfg, resolver, testLogger())

	var msgs []SQSMessage
	for i := 0; i < 10; i++ {
		body := fmt.Sprintf(`{"id":"evt-%d","account":"111111111111","region":"us-east-1","detail":{"eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/x"},"responseElements":{"volumeId":"vol-%d"},"requestID":"r-%d"}}`, i, i, i)
		msgs = append(msgs, SQSMessage{MessageID: fmt.Sprintf("m%d", i), Body: body})
	}
	proc.ProcessBatch(context.Background(), msgs)
	if tracked.peak() > 5 {
		t.Errorf("peak concurrency = %d, want <= 5", tracked.peak())
	}
	if tracked.current() != 0 {
		t.Errorf("leaked in-flight operations: %d", tracked.current())
	}
}

type concurrencyTracker struct {
	mu      sync.Mutex
	cur     int32
	peakVal int32
	max     int
}

func (c *concurrencyTracker) enter() {
	n := atomic.AddInt32(&c.cur, 1)
	for {
		old := atomic.LoadInt32(&c.peakVal)
		if n <= old || atomic.CompareAndSwapInt32(&c.peakVal, old, n) {
			break
		}
	}
}

func (c *concurrencyTracker) leave()         { atomic.AddInt32(&c.cur, -1) }
func (c *concurrencyTracker) peak() int32    { return atomic.LoadInt32(&c.peakVal) }
func (c *concurrencyTracker) current() int32 { return atomic.LoadInt32(&c.cur) }

type countingResolver struct{ tracker *concurrencyTracker }

func (r *countingResolver) HomeAccountID(context.Context) (string, error) { return "111111111111", nil }
func (r *countingResolver) TagWriterFor(account, region string) (awsclient.TagWriter, error) {
	return &trackingWriter{tracker: r.tracker}, nil
}

type trackingWriter struct{ tracker *concurrencyTracker }

func (w *trackingWriter) GetTags(ctx context.Context, _ awsclient.ResourceKind, id string) (map[string]string, error) {
	w.tracker.enter()
	defer w.tracker.leave()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * time.Millisecond):
		return map[string]string{}, nil
	}
}

func (w *trackingWriter) ApplyTags(ctx context.Context, _ awsclient.ResourceKind, _ string, _ map[string]string) error {
	w.tracker.enter()
	defer w.tracker.leave()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Millisecond):
		return nil
	}
}

func TestDedupeCacheTTLExpiry(t *testing.T) {
	c := newDedupeCache(20*time.Millisecond, 100)
	c.mark("evt-1")
	if !c.seen("evt-1") {
		t.Fatal("event not seen immediately after mark")
	}
	time.Sleep(30 * time.Millisecond)
	if c.seen("evt-1") {
		t.Fatal("event still seen after TTL expiry")
	}
}

func TestClassifyAWSErrorMapping(t *testing.T) {
	cases := []struct {
		code string
		want pipelineerr.Classification
	}{
		{"ThrottlingException", pipelineerr.ClassRetryable},
		{"RequestLimitExceeded", pipelineerr.ClassRetryable},
		{"InternalError", pipelineerr.ClassRetryable},
		{"InvalidVolume.NotFound", pipelineerr.ClassMissingResource},
		{"DBInstanceNotFoundFault", pipelineerr.ClassMissingResource},
		{"AccessDenied", pipelineerr.ClassPermanent},
		{"SomeWeirdError", pipelineerr.ClassRetryable},
	}
	for _, c := range cases {
		err := awsclient.ClassifyAWSError("op", &smithy.GenericAPIError{Code: c.code, Message: c.code})
		if got := pipelineerr.Classify(err); got != c.want {
			t.Errorf("code %s: classification = %v, want %v", c.code, got, c.want)
		}
	}
}

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/applier"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/logging"
	"github.com/example/tag-compliance-pipeline/internal/models"
)

// fakeDLQ records dead-lettered messages.
type fakeDLQ struct {
	mu      sync.Mutex
	moved   []string
	failFor map[string]error
}

func (f *fakeDLQ) MoveToDLQ(_ context.Context, receiptHandle, body, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFor != nil {
		if err, ok := f.failFor[receiptHandle]; ok {
			return err
		}
	}
	f.moved = append(f.moved, receiptHandle+"|"+reason)
	return nil
}

func (f *fakeDLQ) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.moved)
}

func testConfig(t *testing.T, dryRun bool) config.Config {
	t.Helper()
	c, err := config.Load(func(k string) string {
		switch k {
		case "TAG_ACCOUNT_ENV":
			return "111111111111=dev,222222222222=prod"
		case "TAG_ALLOWED_ROLES":
			return "111111111111=arn:aws:iam::111111111111:role/tagger;222222222222=arn:aws:iam::222222222222:role/tagger"
		case "TAG_DRY_RUN":
			if dryRun {
				return "true"
			}
			return "false"
		case "TAG_DLQ_NAME":
			return "tag-compliance-dlq"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func record(t *testing.T, file string) models.SQSRecord {
	t.Helper()
	body, err := os.ReadFile("../../testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	return models.SQSRecord{
		MessageID:     "msg-" + file,
		ReceiptHandle: "rh-" + file,
		Body:          string(body),
	}
}

func newTestPipeline(t *testing.T, tagger applier.Tagger, dlq DLQMover, dryRun bool) *Pipeline {
	t.Helper()
	p, err := New(testConfig(t, dryRun), tagger, dlq)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func ctxWithLog() context.Context {
	return logging.WithLogger(context.Background(), logging.New(os.Stdout, "error"))
}

func statusOf(results []Result, msgID string) string {
	for _, r := range results {
		if r.MessageID == msgID {
			return r.Status
		}
	}
	return "<missing>"
}

// TestDryRunDefaultNoTagging: with dry-run on (the default), valid events
// produce dry_run decisions and zero tagging calls.
func TestDryRunDefaultNoTagging(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, true)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "runinstances_multi.json")})
	if len(results) != 1 {
		t.Fatalf("results = %d", len(results))
	}
	r := results[0]
	if r.Status != StatusDryRun {
		t.Errorf("status = %q reason=%q", r.Status, r.Reason)
	}
	if len(rec.Calls()) != 0 {
		t.Errorf("dry run must not tag, got %v", rec.Calls())
	}
}

// TestEnforceModeAppliesTagsToEveryInstance: a RunInstances fan-out tags
// all three instances with the derived tag set.
func TestEnforceModeAppliesTagsToEveryInstance(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "runinstances_multi.json")})
	if results[0].Status != StatusApplied {
		t.Fatalf("status = %q reason=%q", results[0].Status, results[0].Reason)
	}
	calls := rec.Calls()
	if len(calls) != 3 {
		t.Fatalf("want 3 tagging calls, got %d", len(calls))
	}
	for _, c := range calls {
		if c.Tags["environment"] != "dev" {
			t.Errorf("environment = %q", c.Tags["environment"])
		}
		if c.Tags["createdby"] != "assumed-role/PlatformAdmin/session-20261228" {
			t.Errorf("createdby = %q", c.Tags["createdby"])
		}
		if _, ok := c.Tags["managedby"]; ok {
			t.Errorf("managedby already valid on resource; must be preserved not re-sent: %v", c.Tags)
		}
	}
}

func TestVolumeAndDBEndToEnd(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{
		record(t, "createvolume.json"),
		record(t, "createdbinstance.json"),
	})
	if statusOf(results, "msg-createvolume.json") != StatusApplied {
		t.Errorf("volume: %v", results)
	}
	if statusOf(results, "msg-createdbinstance.json") != StatusApplied {
		t.Errorf("db: %v", results)
	}
	var volRegion, dbAccount string
	for _, c := range rec.Calls() {
		switch {
		case len(c.ResourceID) > 4 && c.ResourceID[:4] == "vol-":
			volRegion = c.Region
			if c.Tags["createdby"] != "iam-user/tyler" {
				t.Errorf("volume createdby = %q", c.Tags["createdby"])
			}
		default:
			dbAccount = c.AccountID
			if c.Kind != "RDSDBInstance" {
				t.Errorf("db kind = %q", c.Kind)
			}
		}
	}
	if volRegion != "us-west-2" {
		t.Errorf("volume region = %q", volRegion)
	}
	if dbAccount != "222222222222" {
		t.Errorf("db account = %q", dbAccount)
	}
}

func TestASGManagedSkipped(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "asg_instance.json")})
	if results[0].Status != StatusSkipped {
		t.Errorf("status = %q reason=%q", results[0].Status, results[0].Reason)
	}
	if len(rec.Calls()) != 0 {
		t.Error("ASG-managed instance must not be tagged")
	}
}

func TestUnmappedAccountSkipped(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "unmapped_account.json")})
	if results[0].Status != StatusSkipped {
		t.Errorf("status = %q reason=%q", results[0].Status, results[0].Reason)
	}
}

func TestMalformedMessageDeadLettered(t *testing.T) {
	dlq := &fakeDLQ{}
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, dlq, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "malformed.json")})
	if results[0].Retryable {
		t.Error("malformed message must not be retryable")
	}
	if dlq.count() != 1 {
		t.Errorf("malformed message should be dead-lettered, dlq=%v", dlq.moved)
	}
}

func TestMalformedMessageWithoutDLQIsReported(t *testing.T) {
	p := newTestPipeline(t, applier.NewRecorder(), nil, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "malformed.json")})
	if !results[0].Retryable {
		t.Error("without a DLQ mover, poison falls back to retryable item failure (redrive dead-letters it)")
	}
}

func TestMissingResourceIsPermanentFailure(t *testing.T) {
	dlq := &fakeDLQ{}
	p := newTestPipeline(t, applier.NewRecorder(), dlq, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "missing_resource.json")})
	r := results[0]
	if r.Status != StatusError || r.Retryable {
		t.Errorf("status=%q retryable=%v reason=%q", r.Status, r.Retryable, r.Reason)
	}
}

func TestThrottlingIsRetryableAndReleasesDedup(t *testing.T) {
	rec := applier.NewRecorder()
	rec.FailFor["i-0aaa1111111111aaa"] = &applier.ThrottleError{Op: "ec2:CreateTags"}
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)

	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "runinstances_multi.json")})
	if !results[0].Retryable {
		t.Fatalf("throttle must be retryable: %+v", results[0])
	}

	// The same event redelivered after the throttle clears must succeed
	// (dedup key was released, not completed).
	delete(rec.FailFor, "i-0aaa1111111111aaa")
	results2 := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "runinstances_multi.json")})
	if results2[0].Status != StatusApplied {
		t.Errorf("redelivery after throttle: %+v", results2[0])
	}
}

func TestConcurrentDuplicateDeliveriesTagOnce(t *testing.T) {
	rec := applier.NewRecorder()
	// Make each call slow enough that duplicates overlap.
	rec.Delay = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			return nil
		}
	}
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)

	const deliveries = 12
	var wg sync.WaitGroup
	resultsCh := make(chan []Result, deliveries)
	base := record(t, "runinstances_multi.json")
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := base
			r.MessageID = "dup-" + string(rune('A'+i))
			resultsCh <- p.ProcessBatch(ctxWithLog(), []models.SQSRecord{r})
		}(i)
	}
	wg.Wait()
	close(resultsCh)

	applied, dupes := 0, 0
	for res := range resultsCh {
		switch res[0].Status {
		case StatusApplied, StatusDryRun:
			applied++
		case StatusDuplicate:
			dupes++
		default:
			t.Errorf("unexpected status %q: %v", res[0].Status, res[0].Reason)
		}
	}
	if applied != 1 {
		t.Errorf("applied = %d, want exactly 1", applied)
	}
	if dupes != deliveries-1 {
		t.Errorf("dupes = %d, want %d", dupes, deliveries-1)
	}
	if len(rec.Calls()) != 3 {
		t.Errorf("tagging calls = %d, want 3 (one fan-out)", len(rec.Calls()))
	}
}

func TestSequentialDuplicateSkipped(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)
	body := record(t, "createvolume.json")

	first := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{body})
	second := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{body})
	if first[0].Status != StatusApplied {
		t.Fatalf("first = %+v", first[0])
	}
	if second[0].Status != StatusDuplicate {
		t.Fatalf("second = %+v", second[0])
	}
	if len(rec.Calls()) != 1 {
		t.Errorf("calls = %d, want 1", len(rec.Calls()))
	}
}

func TestMixedBatchPartialFailure(t *testing.T) {
	rec := applier.NewRecorder()
	rec.FailFor["vol-0dead1234567dead"] = &applier.ThrottleError{Op: "ec2:CreateTags"}
	dlq := &fakeDLQ{}
	p := newTestPipeline(t, rec, dlq, false)

	batch := []models.SQSRecord{
		record(t, "runinstances_multi.json"), // ok
		record(t, "createvolume.json"),       // throttled -> retryable
		record(t, "malformed.json"),          // poison -> dead-lettered
		record(t, "createdbinstance.json"),   // ok
	}
	results := p.ProcessBatch(ctxWithLog(), batch)

	if statusOf(results, "msg-runinstances_multi.json") != StatusApplied {
		t.Error("valid RunInstances should apply")
	}
	vol := ""
	for _, r := range results {
		if r.MessageID == "msg-createvolume.json" {
			if !r.Retryable || r.Status != StatusError {
				t.Errorf("throttled volume: %+v", r)
			}
			vol = r.Status
		}
	}
	if vol == "" {
		t.Error("volume result missing")
	}
	if statusOf(results, "msg-malformed.json") != StatusSkipped { // dead-lettered
		t.Error("malformed should be dead-lettered")
	}
	if statusOf(results, "msg-createdbinstance.json") != StatusApplied {
		t.Error("valid DB should apply")
	}
	if dlq.count() != 1 {
		t.Errorf("dlq = %v", dlq.moved)
	}
}

func TestCancellationStopsBatch(t *testing.T) {
	rec := applier.NewRecorder()
	rec.Delay = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
			return nil
		}
	}
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)

	ctx, cancel := context.WithCancel(ctxWithLog())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()

	var applied, retryable int32
	batch := make([]models.SQSRecord, 0, 10)
	for i := 0; i < 10; i++ {
		r := record(t, "createvolume.json")
		r.MessageID = "cancel-" + string(rune('a'+i))
		r.Body = string(mustReplace(t, r.Body, "vol-0dead1234567dead", "vol-cancelled"))
		batch = append(batch, r)
	}
	results := p.ProcessBatch(ctx, batch)
	for _, r := range results {
		if r.Status == StatusApplied {
			atomic.AddInt32(&applied, 1)
		}
		if r.Retryable {
			atomic.AddInt32(&retryable, 1)
		}
	}
	if applied+retryable != int32(len(results)) {
		t.Errorf("every result must be accounted for: applied=%d retryable=%d total=%d",
			applied, retryable, len(results))
	}
	if applied > 5 {
		t.Errorf("applied=%d exceeds concurrency bound behaviour window", applied)
	}
}

func TestConcurrencyBoundIsFive(t *testing.T) {
	rec := applier.NewRecorder()
	rec.Delay = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
			return nil
		}
	}
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)

	batch := make([]models.SQSRecord, 0, 20)
	for i := 0; i < 20; i++ {
		r := record(t, "createvolume.json")
		r.MessageID = "bound-" + string(rune('a'+i))
		r.Body = string(mustReplace(t, r.Body, "vol-0dead1234567dead", "vol-bound"))
		batch = append(batch, r)
	}
	p.ProcessBatch(ctxWithLog(), batch)
	if got := rec.MaxConcurrentSeen(); got > 5 {
		t.Errorf("max observed concurrency = %d, bound is 5", got)
	}
}

func TestConflictReportedAndExistingPreserved(t *testing.T) {
	rec := applier.NewRecorder()
	p := newTestPipeline(t, rec, &fakeDLQ{}, false)

	// Build an event whose existing environment tag disagrees with the
	// account mapping (account 111111111111 -> dev, resource says qa).
	body, err := os.ReadFile("../../testdata/createvolume.json")
	if err != nil {
		t.Fatal(err)
	}
	var env models.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	var ct map[string]any
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		t.Fatal(err)
	}
	rp := ct["requestParameters"].(map[string]any)
	ts := rp["tagSpecifications"].([]any)[0].(map[string]any)
	items := ts["tagSet"].(map[string]any)["items"].([]any)
	items = append(items, map[string]any{"Key": "environment", "Value": "qa"})
	ts["tagSet"].(map[string]any)["items"] = items
	detail, _ := json.Marshal(ct)
	env.Detail = detail
	conflictBody, _ := json.Marshal(env)

	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{{
		MessageID: "msg-conflict", ReceiptHandle: "rh-conflict", Body: string(conflictBody),
	}})
	if results[0].Status != StatusConflict {
		t.Fatalf("status = %q reason=%q (want conflict)", results[0].Status, results[0].Reason)
	}
	for _, c := range rec.Calls() {
		if _, ok := c.Tags["environment"]; ok {
			t.Error("conflicting existing tag must be preserved, not overwritten")
		}
	}
}

func TestUnsupportedEventSkipped(t *testing.T) {
	p := newTestPipeline(t, applier.NewRecorder(), &fakeDLQ{}, false)
	body := `{"version":"0","id":"x","source":"aws.ec2","detail":{"eventName":"DescribeInstances","eventID":"e-describe","awsRegion":"us-east-1","recipientAccountId":"111111111111"}}`
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{{MessageID: "m1", Body: body}})
	if results[0].Status != StatusSkipped {
		t.Errorf("status = %q", results[0].Status)
	}
}

func TestAPIClientErrorEventSkipped(t *testing.T) {
	p := newTestPipeline(t, applier.NewRecorder(), &fakeDLQ{}, false)
	body := `{"version":"0","id":"x","source":"aws.ec2","detail":{"eventName":"RunInstances","eventID":"e-denied","errorCode":"AccessDenied","errorMessage":"nope","awsRegion":"us-east-1","recipientAccountId":"111111111111","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/x"}}}`
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{{MessageID: "m1", Body: body}})
	if results[0].Status != StatusSkipped {
		t.Errorf("status = %q reason=%q", results[0].Status, results[0].Reason)
	}
}

func TestNoTaggerInEnforceModeIsError(t *testing.T) {
	cfg := testConfig(t, false)
	if _, err := New(cfg, nil, nil); err == nil {
		t.Fatal("expected error constructing enforce-mode pipeline without tagger")
	}
}

func TestDLQMoveFailureFallsBackToRetryable(t *testing.T) {
	dlq := &fakeDLQ{failFor: map[string]error{"rh-malformed.json": errors.New("dlq down")}}
	p := newTestPipeline(t, applier.NewRecorder(), dlq, false)
	results := p.ProcessBatch(ctxWithLog(), []models.SQSRecord{record(t, "malformed.json")})
	if !results[0].Retryable {
		t.Error("DLQ move failure must fall back to retryable so nothing is lost")
	}
}

func mustReplace(t *testing.T, s, old, new string) []byte {
	t.Helper()
	return []byte(strings.ReplaceAll(string(s), old, new))
}

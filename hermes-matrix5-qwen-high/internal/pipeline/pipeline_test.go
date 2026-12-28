package pipeline

import (
	"context"
	"encoding/json"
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

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"github.com/example/tag-compliance-pipeline/internal/config"
)

// --- fakes -----------------------------------------------------------------

// fakeStore is an in-memory TagStore that overwrites by key (mirroring
// AWS CreateTags semantics) and can be told to fail transiently or
// permanently.
type fakeStore struct {
	mu        sync.Mutex
	tags      map[string]map[string]string
	describeF func(id string) error // error to inject on DescribeTags
	addF      func(id string) error // error to inject on AddTags
	inFlight  atomic.Int32
	maxInFlt  atomic.Int32
	describes atomic.Int32
	adds      atomic.Int32
	block     chan struct{} // when non-nil, DescribeTags waits on it
}

func newFakeStore() *fakeStore {
	return &fakeStore{tags: map[string]map[string]string{}}
}

func (f *fakeStore) track() {
	n := f.inFlight.Add(1)
	for {
		cur := f.maxInFlt.Load()
		if n <= cur || f.maxInFlt.CompareAndSwap(cur, n) {
			break
		}
	}
}

func (f *fakeStore) DescribeTags(_ context.Context, _ awsapi.ResourceKind, id string) ([]awsapi.Tag, error) {
	f.track()
	defer f.inFlight.Add(-1)
	f.describes.Add(1)
	if f.block != nil {
		<-f.block
	}
	if f.describeF != nil {
		if err := f.describeF(id); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []awsapi.Tag
	for k, v := range f.tags[id] {
		out = append(out, awsapi.Tag{Key: k, Value: v})
	}
	return out, nil
}

func (f *fakeStore) AddTags(_ context.Context, _ awsapi.ResourceKind, id string, tags []awsapi.Tag) error {
	f.track()
	defer f.inFlight.Add(-1)
	f.adds.Add(1)
	if f.addF != nil {
		if err := f.addF(id); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tags[id] == nil {
		f.tags[id] = map[string]string{}
	}
	for _, t := range tags {
		f.tags[id][t.Key] = t.Value // overwrite semantics, like CreateTags
	}
	return nil
}

func (f *fakeStore) tagKeys(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k := range f.tags[id] {
		keys = append(keys, k)
	}
	return keys
}

// fakeFactory hands out one shared store.
type fakeFactory struct {
	store awsapi.TagStore
	err   error
	calls atomic.Int32
}

func (f *fakeFactory) StoreFor(_ context.Context, _ string, _ string) (awsapi.TagStore, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return f.store, nil
}

// --- helpers ----------------------------------------------------------------

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(data)
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.LoadFromEnv(func(k string) string {
		switch k {
		case "TAG_ACCOUNT_ENV_MAP":
			return `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`
		case "TAG_MEMBER_ROLES":
			return `{"222222222222":"arn:aws:iam::222222222222:role/tag-writer","333333333333":"arn:aws:iam::333333333333:role/tag-writer"}`
		case "TAG_HUB_ACCOUNT_ID":
			return "111111111111"
		case "TAG_DRY_RUN":
			return "false"
		case "TAG_RETRY_BASE_BACKOFF_MS":
			return "1"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func newTestProcessor(t *testing.T, cfg *config.Config, store awsapi.TagStore) *Processor {
	t.Helper()
	factory := &fakeFactory{store: store}
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	p := New(cfg, factory, log)
	p.sleep = func(ctx context.Context, d time.Duration) error { return nil }
	return p
}

func sqsEvent(bodies ...string) events.SQSEvent {
	evt := events.SQSEvent{}
	for i, b := range bodies {
		evt.Records = append(evt.Records, events.SQSMessage{
			MessageId: fmt.Sprintf("msg-%d", i),
			Body:      b,
		})
	}
	return evt
}

func wrapEnvelope(t *testing.T, cloudtrailJSON string) string {
	t.Helper()
	var raw json.RawMessage = json.RawMessage(cloudtrailJSON)
	env, err := json.Marshal(map[string]interface{}{
		"version":     "0",
		"detail-type": "AWS API Call via CloudTrail",
		"detail":      raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(env)
}

// --- tests ------------------------------------------------------------------

func TestApplyTagsAllThreeResourceTypes(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	// Pre-create the RDS instance so DescribeDBInstances-equivalent works.
	store.tags["orders-db-prod"] = map[string]string{"Name": "orders-db"}
	p := newTestProcessor(t, cfg, store)

	bodies := []string{
		loadFixture(t, "runinstances_multi.json"),
		loadFixture(t, "createvolume.json"),
		loadFixture(t, "createdbinstance.json"),
	}
	resp, err := p.Handler(context.Background(), sqsEvent(bodies...))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", resp.BatchItemFailures)
	}

	// Both instances from the multi-instance RunInstances event.
	for _, id := range []string{"i-0abcdef1234567890", "i-0abcdef0987654321"} {
		keys := store.tagKeys(id)
		if len(keys) != 3 {
			t.Errorf("%s tags = %v, want environment/managedby/createdby", id, keys)
		}
	}
	if store.tags["vol-0fedcba9876543210"]["environment"] != "qa" {
		t.Errorf("volume environment = %q, want qa (account 222222222222)", store.tags["vol-0fedcba9876543210"]["environment"])
	}
	if store.tags["orders-db-prod"]["environment"] != "prod" {
		t.Errorf("rds environment = %q, want prod", store.tags["orders-db-prod"]["environment"])
	}
	if store.tags["orders-db-prod"]["Name"] != "orders-db" {
		t.Error("existing Name tag must be preserved")
	}
	if store.tags["i-0abcdef1234567890"]["createdby"] != "iam-role/PlatformAdminRole" {
		t.Errorf("createdby = %q", store.tags["i-0abcdef1234567890"]["createdby"])
	}
}

func TestDryRunByDefaultDoesNotWrite(t *testing.T) {
	cfg := testConfig(t)
	cfg.DryRun = true
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	resp, err := p.Handler(context.Background(), sqsEvent(loadFixture(t, "runinstances_multi.json")))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", resp.BatchItemFailures)
	}
	if store.adds.Load() != 0 {
		t.Errorf("dry run performed %d AddTags calls", store.adds.Load())
	}
	if len(store.tagKeys("i-0abcdef1234567890")) != 0 {
		t.Error("dry run wrote tags")
	}
}

func TestDryRunDefaultsToTrue(t *testing.T) {
	cfg, err := config.LoadFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Error("DryRun must default to true")
	}
}

func TestASGManagedSkipped(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	resp, err := p.Handler(context.Background(), sqsEvent(loadFixture(t, "runinstances_asg.json")))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", resp.BatchItemFailures)
	}
	if store.describes.Load() != 0 {
		t.Error("ASG-managed instance should not be described/tagged")
	}
}

func TestMalformedAndFailedEventsAcked(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	failedCall := `{"eventID":"x1","eventName":"RunInstances","awsRegion":"us-east-1","errorMessage":"Client.InternalError"}`
	bodies := []string{
		`{not json at all`,
		`{"eventID":"x2"}`,
		failedCall,
		`{"eventID":"x3","eventName":"DescribeInstances","awsRegion":"us-east-1"}`,
		loadFixture(t, "runinstances_multi.json"),
	}
	resp, err := p.Handler(context.Background(), sqsEvent(bodies...))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	// Only the valid fixture should have been processed; nothing fails.
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("malformed/unsupported messages must be acked, got failures %v", resp.BatchItemFailures)
	}
	if store.adds.Load() == 0 {
		t.Error("valid fixture in mixed batch was not processed")
	}
}

func TestMissingResourceAckedNotRetried(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	// RDS describe reports the instance is gone.
	store.describeF = func(id string) error {
		if id == "orders-db-prod" {
			return awsapi.ErrResourceMissing
		}
		return nil
	}
	p := newTestProcessor(t, cfg, store)

	resp, err := p.Handler(context.Background(), sqsEvent(loadFixture(t, "createdbinstance.json")))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("missing resource must be acked, failures: %v", resp.BatchItemFailures)
	}
}

func TestTransientRetriedThenSucceeds(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	var attempts atomic.Int32
	store.describeF = func(id string) error {
		if attempts.Add(1) <= 2 {
			return &awsapi.TransientError{Err: errors.New("Throttling: rate exceeded"), Code: "Throttling"}
		}
		return nil
	}
	p := newTestProcessor(t, cfg, store)

	resp, err := p.Handler(context.Background(), sqsEvent(loadFixture(t, "createvolume.json")))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("transient errors should be retried in-function, failures: %v", resp.BatchItemFailures)
	}
	if attempts.Load() != 3 {
		t.Errorf("describe attempts = %d, want 3 (2 throttled + 1 success)", attempts.Load())
	}
	if store.adds.Load() != 1 {
		t.Errorf("adds = %d, want 1", store.adds.Load())
	}
}

func TestPersistentFailureReportedAsBatchItemFailure(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	store.addF = func(id string) error {
		if strings.HasPrefix(id, "i-") {
			return errors.New("AccessDenied: not permitted") // permanent
		}
		return nil
	}
	p := newTestProcessor(t, cfg, store)

	good := loadFixture(t, "createvolume.json")
	bad := loadFixture(t, "runinstances_multi.json")
	evt := events.SQSEvent{
		Records: []events.SQSMessage{
			{MessageId: "good-1", Body: good},
			{MessageId: "bad-1", Body: bad},
		},
	}
	resp, err := p.Handler(context.Background(), evt)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "bad-1" {
		t.Errorf("failures = %+v, want only bad-1", resp.BatchItemFailures)
	}
	// The good message must have been applied despite the bad one failing.
	if len(store.tagKeys("vol-0fedcba9876543210")) != 3 {
		t.Errorf("good message tags = %v", store.tagKeys("vol-0fedcba9876543210"))
	}
}

func TestConcurrentDuplicateDeliveryIsSafe(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrency = 5
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	body := loadFixture(t, "runinstances_multi.json")
	// Same event delivered 10 times concurrently (SQS at-least-once).
	var bodies []string
	for i := 0; i < 10; i++ {
		bodies = append(bodies, body)
	}
	evt := sqsEvent(bodies...)
	resp, err := p.Handler(context.Background(), evt)
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %v", resp.BatchItemFailures)
	}
	// Overwrite semantics: exactly 3 tags per instance regardless of races.
	for _, id := range []string{"i-0abcdef1234567890", "i-0abcdef0987654321"} {
		if keys := store.tagKeys(id); len(keys) != 3 {
			t.Errorf("%s final tags = %v, want exactly 3", id, keys)
		}
	}
}

func TestConcurrentHandlerInvocationsSharedStore(t *testing.T) {
	// Simulates multiple Lambda invocations (different containers would not
	// share state; same-process concurrency exercises the race detector).
	cfg := testConfig(t)
	cfg.MaxConcurrency = 5
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	body := loadFixture(t, "runinstances_multi.json")
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := p.Handler(context.Background(), sqsEvent(body))
			_ = resp
			if err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent invocation: %v", err)
	}
	if keys := store.tagKeys("i-0abcdef1234567890"); len(keys) != 3 {
		t.Errorf("tags after concurrent invocations = %v", keys)
	}
}

func TestConcurrencyIsBounded(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrency = 2
	store := newFakeStore()
	release := make(chan struct{})
	store.block = release
	p := newTestProcessor(t, cfg, store)

	var bodies []string
	for i := 0; i < 6; i++ {
		bodies = append(bodies, loadFixture(t, "runinstances_multi.json"))
	}
	done := make(chan struct{})
	go func() {
		p.Handler(context.Background(), sqsEvent(bodies...))
		close(done)
	}()

	// Give workers time to pile up, then release.
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-done

	if max := store.maxInFlt.Load(); max > 2 {
		t.Errorf("max in-flight = %d, exceed configured bound of 2", max)
	}
}

func TestCancellationFailsRemainingMessages(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxConcurrency = 1
	store := newFakeStore()
	release := make(chan struct{})
	store.block = release
	p := newTestProcessor(t, cfg, store)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan events.SQSEventResponse, 1)
	go func() {
		resp, _ := p.Handler(ctx, sqsEvent(
			loadFixture(t, "runinstances_multi.json"),
			loadFixture(t, "createvolume.json"),
		))
		done <- resp
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()
	close(release) // unblock the in-flight worker so it can observe cancellation

	select {
	case resp := <-done:
		// The cancelled/remaining message must be reported for redelivery.
		if len(resp.BatchItemFailures) == 0 {
			t.Error("cancellation should produce at least one batch item failure")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancellation")
	}
}

func TestEventBridgeEnvelopeProcessed(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	resp, err := p.Handler(context.Background(), sqsEvent(wrapEnvelope(t, loadFixture(t, "createvolume.json"))))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %v", resp.BatchItemFailures)
	}
	if store.tags["vol-0fedcba9876543210"]["environment"] != "qa" {
		t.Error("enveloped event not processed")
	}
}

func TestUnmappedAccountSkipped(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	// Rewrite the volume fixture into an account with no mapping.
	body := strings.Replace(loadFixture(t, "createvolume.json"), "222222222222", "999999999999", -1)
	resp, err := p.Handler(context.Background(), sqsEvent(body))
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("unmapped account should be acked, failures: %v", resp.BatchItemFailures)
	}
	if store.adds.Load() != 0 {
		t.Error("unmapped account was tagged")
	}
}

func TestDedupSkipsRepeatWithinTTL(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	p := newTestProcessor(t, cfg, store)

	body := loadFixture(t, "createvolume.json")
	if _, err := p.Handler(context.Background(), sqsEvent(body)); err != nil {
		t.Fatal(err)
	}
	addsAfterFirst := store.adds.Load()
	if _, err := p.Handler(context.Background(), sqsEvent(body)); err != nil {
		t.Fatal(err)
	}
	if store.adds.Load() != addsAfterFirst {
		t.Error("duplicate event within TTL was reprocessed")
	}
}

func TestStructuredLogsAreJSON(t *testing.T) {
	cfg := testConfig(t)
	store := newFakeStore()
	var buf strings.Builder
	p := New(cfg, &fakeFactory{store: store}, slog.New(slog.NewJSONHandler(&buf, nil)))

	if _, err := p.Handler(context.Background(), sqsEvent(loadFixture(t, "createvolume.json"))); err != nil {
		t.Fatal(err)
	}
	var entry map[string]interface{}
	if err := json.Unmarshal([]byte(strings.SplitN(buf.String(), "\n", 2)[0]), &entry); err != nil {
		t.Fatalf("log line is not JSON: %v (line: %q)", err, strings.SplitN(buf.String(), "\n", 2)[0])
	}
	if _, ok := entry["time"]; !ok {
		t.Error("structured log missing time field")
	}
}

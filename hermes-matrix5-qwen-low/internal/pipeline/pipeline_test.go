package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tagenforcer/internal/awsapi"
	"tagenforcer/internal/config"
)

// fakeClients implements awsapi.AccountTagClients with an in-memory store.
type fakeClients struct {
	mu       sync.Mutex
	tags     map[string]map[string]string // resourceID -> tags
	exists   map[string]bool
	applyErr map[string]error // resourceID -> forced error
	calls    int64
	maxPar   atomic.Int32
	curPar   atomic.Int32
	delay    time.Duration
}

func newFakeClients() *fakeClients {
	return &fakeClients{
		tags:     map[string]map[string]string{},
		exists:   map[string]bool{},
		applyErr: map[string]error{},
	}
}

func (f *fakeClients) seed(id string, tags map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exists[id] = true
	f.tags[id] = tags
}

type fakeClient struct {
	f      *fakeClients
	acct   string
	region string
}

func (f *fakeClients) For(accountID, region string) (awsapi.TagClient, error) {
	return &fakeClient{f: f, acct: accountID, region: region}, nil
}

func (c *fakeClient) DescribeTags(ctx context.Context, resourceID string) (map[string]string, bool, error) {
	c.f.trackStart()
	defer c.f.trackEnd()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if !c.f.exists[resourceID] {
		return nil, false, nil
	}
	out := map[string]string{}
	for k, v := range c.f.tags[resourceID] {
		out[k] = v
	}
	return out, true, nil
}

func (c *fakeClient) ApplyTags(ctx context.Context, resourceID string, tags map[string]string) error {
	c.f.trackStart()
	defer c.f.trackEnd()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if err := c.f.applyErr[resourceID]; err != nil {
		return err
	}
	if !c.f.exists[resourceID] {
		return errors.New("no such resource")
	}
	for k, v := range tags {
		c.f.tags[resourceID][k] = v
	}
	return nil
}

func (f *fakeClients) trackStart() {
	atomic.AddInt64(&f.calls, 1)
	n := f.curPar.Add(1)
	for {
		old := f.maxPar.Load()
		if n <= old || f.maxPar.CompareAndSwap(old, n) {
			break
		}
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
}

func (f *fakeClients) trackEnd() { f.curPar.Add(-1) }

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	env := map[string]string{
		"TAGPIPE_DRY_RUN":          "false",
		"TAGPIPE_ACCOUNT_ENV_JSON": `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`,
		"TAGPIPE_OWN_ACCOUNT":      "111111111111",
	}
	cfg, err := config.LoadFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func newTestProcessor(t *testing.T, f *fakeClients) *Processor {
	t.Helper()
	cfg := testConfig(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, f, logger)
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return string(data)
}

func TestProcessRunInstancesTagsAllInstances(t *testing.T) {
	f := newFakeClients()
	f.seed("i-0aaa1111bbbb2222", map[string]string{})
	f.seed("i-0ccc3333dddd4444", map[string]string{})
	p := newTestProcessor(t, f)

	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "runinstances.json")}})
	if len(results) != 1 || results[0].Outcome != OutcomeProcessed {
		t.Fatalf("results: %+v", results)
	}
	for _, id := range []string{"i-0aaa1111bbbb2222", "i-0ccc3333dddd4444"} {
		tags := f.tags[id]
		if tags["environment"] != "dev" || tags["createdby"] != "assumed-role/TagEnforcerRole/deploy-session" || tags["managedby"] != "platform-tagging" {
			t.Fatalf("%s tags = %+v", id, tags)
		}
	}
}

func TestProcessVolumeAndRDS(t *testing.T) {
	f := newFakeClients()
	f.seed("vol-0abc1234def567890", map[string]string{})
	f.seed("orders-db-prod-01", map[string]string{})
	p := newTestProcessor(t, f)

	msgs := []Message{
		{MessageID: "mv", Body: fixture(t, "createvolume.json")},
		{MessageID: "mr", Body: fixture(t, "createdbinstance.json")},
	}
	results := p.ProcessBatch(context.Background(), msgs)
	for _, r := range results {
		if r.Outcome != OutcomeProcessed {
			t.Fatalf("result %+v err %v", r, r.Err)
		}
	}
	if f.tags["vol-0abc1234def567890"]["environment"] != "qa" {
		t.Fatalf("volume env = %v", f.tags["vol-0abc1234def567890"])
	}
	if f.tags["orders-db-prod-01"]["environment"] != "prod" {
		t.Fatalf("rds env = %v", f.tags["orders-db-prod-01"])
	}
}

func TestASGManagedSkipped(t *testing.T) {
	f := newFakeClients()
	f.seed("i-0asg555566667777", map[string]string{})
	p := newTestProcessor(t, f)

	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m", Body: fixture(t, "runinstances-asg.json")}})
	if results[0].Outcome != OutcomeSkipped {
		t.Fatalf("expected skipped, got %+v", results[0])
	}
	if len(f.tags["i-0asg555566667777"]) != 0 {
		t.Fatalf("ASG resource must not be tagged: %+v", f.tags["i-0asg55556666777777"])
	}
}

func TestMalformedMessageDropped(t *testing.T) {
	f := newFakeClients()
	p := newTestProcessor(t, f)
	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m", Body: "{not json"}})
	if results[0].Outcome != OutcomeDropped {
		t.Fatalf("expected dropped, got %+v", results[0])
	}
}

func TestUnsupportedEventSkipped(t *testing.T) {
	f := newFakeClients()
	p := newTestProcessor(t, f)
	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m", Body: fixture(t, "unsupported-event.json")}})
	if results[0].Outcome != OutcomeSkipped {
		t.Fatalf("expected skipped, got %+v", results[0])
	}
}

func TestMissingResourceSkippedNotFailed(t *testing.T) {
	f := newFakeClients() // no resources seeded
	p := newTestProcessor(t, f)
	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m", Body: fixture(t, "createvolume.json")}})
	// Resource vanished before tagging: message is acknowledged (dropped/skipped),
	// never retried forever.
	if results[0].Outcome == OutcomeFailed {
		t.Fatalf("missing resource must not fail the batch: %+v", results[0])
	}
}

func TestTransientErrorFailsMessageForRedelivery(t *testing.T) {
	f := newFakeClients()
	f.seed("i-0aaa1111bbbb2222", map[string]string{})
	f.seed("i-0ccc3333dddd4444", map[string]string{})
	f.applyErr["i-0ccc3333dddd4444"] = errors.New("ThrottlingException: rate exceeded")
	p := newTestProcessor(t, f)

	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m", Body: fixture(t, "runinstances.json")}})
	if results[0].Outcome != OutcomeFailed {
		t.Fatalf("expected failed, got %+v", results[0])
	}
	// The dedupe entry must be released so redelivery reprocesses both instances.
	key := dedupeKey(fixture(t, "runinstances.json"))
	p.dedupe.mu.Lock()
	_, marked := p.dedupe.entries[key]
	p.dedupe.mu.Unlock()
	if marked {
		t.Fatal("dedupe key must be released after transient failure")
	}
}

func TestDuplicateDeliveryProcessedOnce(t *testing.T) {
	f := newFakeClients()
	f.seed("i-0aaa1111bbbb2222", map[string]string{})
	f.seed("i-0ccc3333dddd4444", map[string]string{})
	p := newTestProcessor(t, f)

	body := fixture(t, "runinstances.json")
	// Two batches delivered concurrently (SQS at-least-once + EventBridge retry).
	var wg sync.WaitGroup
	outcomes := make([][]Result, 2)
	for i := range outcomes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i] = p.ProcessBatch(context.Background(), []Message{{MessageID: fmt.Sprintf("m%d", i), Body: body}})
		}(i)
	}
	wg.Wait()

	processed, skipped := 0, 0
	for _, rs := range outcomes {
		switch rs[0].Outcome {
		case OutcomeProcessed:
			processed++
		case OutcomeSkipped:
			skipped++
		default:
			t.Fatalf("unexpected outcome %+v", rs[0])
		}
	}
	if processed != 1 || skipped != 1 {
		t.Fatalf("expected exactly one processed and one skipped, got processed=%d skipped=%d", processed, skipped)
	}
}

func TestSequentialDuplicateSkipped(t *testing.T) {
	f := newFakeClients()
	f.seed("i-0aaa1111bbbb2222", map[string]string{})
	f.seed("i-0ccc3333dddd4444", map[string]string{})
	p := newTestProcessor(t, f)

	body := fixture(t, "runinstances.json")
	r1 := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: body}})
	r2 := p.ProcessBatch(context.Background(), []Message{{MessageID: "m2", Body: body}})
	if r1[0].Outcome != OutcomeProcessed || r2[0].Outcome != OutcomeSkipped {
		t.Fatalf("got %v then %v", r1[0].Outcome, r2[0].Outcome)
	}
}

func TestConcurrencyBoundedToFive(t *testing.T) {
	f := newFakeClients()
	f.delay = 20 * time.Millisecond
	for i := 0; i < 12; i++ {
		f.seed(fmt.Sprintf("vol-%013d", i), map[string]string{})
	}
	p := newTestProcessor(t, f)
	if p.cfg.MaxConcurrency != 5 {
		t.Fatalf("test config should bound concurrency to 5, got %d", p.cfg.MaxConcurrency)
	}

	var msgs []Message
	for i := 0; i < 12; i++ {
		body := fmt.Sprintf(`{"id":"v%d","detail-type":"AWS API Call via CloudTrail","region":"eu-west-1","detail":{"eventName":"CreateVolume","awsRegion":"eu-west-1","userIdentity":{"userName":"ci-bot","type":"IAMUser"},"responseElements":{"volumeId":"vol-%013d"},"recipientAccountId":"222222222222"}}`, i, i)
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("m%d", i), Body: body})
	}
	results := p.ProcessBatch(context.Background(), msgs)
	for _, r := range results {
		if r.Outcome != OutcomeProcessed {
			t.Fatalf("result %+v err %v", r, r.Err)
		}
	}
	if got := f.maxPar.Load(); got > 5 {
		t.Fatalf("max observed concurrency %d exceeds bound 5", got)
	}
}

func TestCancellationStopsProcessing(t *testing.T) {
	f := newFakeClients()
	f.delay = 200 * time.Millisecond
	for i := 0; i < 10; i++ {
		f.seed(fmt.Sprintf("vol-%013d", i), map[string]string{})
	}
	p := newTestProcessor(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	var msgs []Message
	for i := 0; i < 10; i++ {
		body := fmt.Sprintf(`{"id":"c%d","detail-type":"AWS API Call via CloudTrail","region":"eu-west-1","detail":{"eventName":"CreateVolume","awsRegion":"eu-west-1","userIdentity":{"userName":"ci-bot","type":"IAMUser"},"responseElements":{"volumeId":"vol-%013d"},"recipientAccountId":"222222222222"}}`, i, i)
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("m%d", i), Body: body})
	}
	start := time.Now()
	results := p.ProcessBatch(ctx, msgs)
	elapsed := time.Since(start)

	failed := 0
	for _, r := range results {
		if r.Outcome == OutcomeFailed {
			failed++
		}
	}
	if failed == 0 {
		t.Fatal("expected cancelled messages to be reported as failed for redelivery")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("cancellation did not stop processing promptly (took %v)", elapsed)
	}
}

func TestDryRunDoesNotApplyTags(t *testing.T) {
	f := newFakeClients()
	f.seed("vol-0abc1234def567890", map[string]string{})
	cfg := testConfig(t)
	cfg.DryRun = true
	p := New(cfg, f, slog.New(slog.NewTextHandler(os.Stderr, nil)))

	results := p.ProcessBatch(context.Background(), []Message{{MessageID: "m", Body: fixture(t, "createvolume.json")}})
	if results[0].Outcome != OutcomeProcessed {
		t.Fatalf("dry run should still process: %+v", results[0])
	}
	if len(f.tags["vol-0abc1234def567890"]) != 0 {
		t.Fatalf("dry run must not apply tags: %+v", f.tags["vol-0abc1234def567890"])
	}
}

func TestDefaultDryRunIsTrue(t *testing.T) {
	cfg, err := config.LoadFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if !cfg.DryRun {
		t.Fatal("dry-run must default to true")
	}
}

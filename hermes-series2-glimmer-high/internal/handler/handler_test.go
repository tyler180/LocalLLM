package handler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tagcompliance/internal/config"
	"tagcompliance/internal/eventparse"
	"tagcompliance/internal/tagging"
)

// fakeTagger is an in-memory Tagger. Get/Apply errors can be injected
// per resource ID via the *ErrFor functions, which receive the attempt
// number (1-based) for that resource.
type fakeTagger struct {
	mu          sync.Mutex
	existing    map[string]map[string]string // by resource ID
	getAttempts map[string]int
	applyCalls  map[string][]map[string]string
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	getErrFor   func(ref eventparse.ResourceRef, attempt int) error
	applyErrFor func(ref eventparse.ResourceRef, attempt int) error
	getDelay    time.Duration
}

func newFakeTagger() *fakeTagger {
	return &fakeTagger{
		existing:    map[string]map[string]string{},
		getAttempts: map[string]int{},
		applyCalls:  map[string][]map[string]string{},
	}
}

func (f *fakeTagger) GetTags(_ context.Context, ref eventparse.ResourceRef) (map[string]string, error) {
	cur := f.inFlight.Add(1)
	for {
		old := f.maxInFlight.Load()
		if cur <= old || f.maxInFlight.CompareAndSwap(old, cur) {
			break
		}
	}
	defer f.inFlight.Add(-1)
	if f.getDelay > 0 {
		time.Sleep(f.getDelay)
	}
	f.mu.Lock()
	f.getAttempts[ref.ID]++
	attempt := f.getAttempts[ref.ID]
	fn := f.getErrFor
	existing := f.existing[ref.ID]
	f.mu.Unlock()
	if fn != nil {
		if err := fn(ref, attempt); err != nil {
			return nil, err
		}
	}
	out := map[string]string{}
	for k, v := range existing {
		out[k] = v
	}
	return out, nil
}

func (f *fakeTagger) ApplyTags(_ context.Context, ref eventparse.ResourceRef, tags map[string]string) error {
	f.mu.Lock()
	f.getAttempts["apply:"+ref.ID]++
	attempt := f.getAttempts["apply:"+ref.ID]
	fn := f.applyErrFor
	cp := make(map[string]string, len(tags))
	for k, v := range tags {
		cp[k] = v
	}
	f.applyCalls[ref.ID] = append(f.applyCalls[ref.ID], cp)
	f.mu.Unlock()
	if fn != nil {
		return fn(ref, attempt)
	}
	return nil
}

func (f *fakeTagger) applyCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.applyCalls[id])
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun:       dryRun,
		ManagedBy:    "tag-compliance",
		OwnAccountID: "111111111111",
		EnvironmentByAccount: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		RoleByAccount: map[string]string{
			"222222222222": "arn:aws:iam::222222222222:role/tag-compliance",
			"333333333333": "arn:aws:iam::333333333333:role/tag-compliance",
		},
		MaxRetries:     2,
		MaxConcurrency: 5,
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestDryRunDoesNotApply(t *testing.T) {
	fake := newFakeTagger()
	p := NewProcessor(testConfig(true), fake, nil)
	failures, err := p.Process(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "runinstances-multi.json")}})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if fake.applyCount("i-0aaa1111") != 0 || fake.applyCount("i-0bbb2222") != 0 {
		t.Error("dry-run must not call ApplyTags")
	}
}

func TestAppliesMissingTagsAndPreservesExisting(t *testing.T) {
	fake := newFakeTagger()
	// First instance already has a (conflicting) environment and a
	// managedby; the second has nothing.
	fake.existing["i-0aaa1111"] = map[string]string{
		"environment": "prod", // conflicts with dev mapping for 111...
		"managedby":   "someone-else",
		"team":        "blue",
	}
	p := NewProcessor(testConfig(false), fake, nil)
	failures, err := p.Process(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "runinstances-multi.json")}})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if got := fake.applyCount("i-0aaa1111"); got != 1 {
		t.Fatalf("i-0aaa1111: Apply called %d times, want 1 (only the missing createdby)", got)
	}
	// Only createdby is applied; the existing environment/managedby
	// (even though environment conflicts with the dev mapping) are preserved.
	if applied := fake.applyCalls["i-0aaa1111"][0]; len(applied) != 1 || applied["createdby"] != "deploy-role" {
		t.Fatalf("i-0aaa1111 applied = %v, want only createdby", applied)
	}
	if got := fake.applyCount("i-0bbb2222"); got != 1 {
		t.Fatalf("i-0bbb2222: Apply called %d times, want 1", got)
	}
	applied := fake.applyCalls["i-0bbb2222"][0]
	if applied["environment"] != "dev" || applied["managedby"] != "tag-compliance" || applied["createdby"] != "deploy-role" {
		t.Errorf("applied tags = %v", applied)
	}
}

func TestCreateVolumeAndDBInstance(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		id      string
		env     string
		created string
	}{
		{"createvolume.json", "vol-0c1d2e3f", "qa", "alice"},
		{"createdbinstance.json", "orders-db", "prod", "db-deploy-role"},
	} {
		fake := newFakeTagger()
		p := NewProcessor(testConfig(false), fake, nil)
		failures, err := p.Process(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, tc.fixture)}})
		if err != nil || len(failures) != 0 {
			t.Fatalf("%s: failures=%v err=%v", tc.fixture, failures, err)
		}
		if fake.applyCount(tc.id) != 1 {
			t.Fatalf("%s: Apply for %s = %d, want 1", tc.fixture, tc.id, fake.applyCount(tc.id))
		}
		applied := fake.applyCalls[tc.id][0]
		if applied["environment"] != tc.env || applied["createdby"] != tc.created {
			t.Errorf("%s applied = %v", tc.fixture, applied)
		}
	}
}

func TestAutoScalingEventIsSkippedWithoutTagging(t *testing.T) {
	fake := newFakeTagger()
	p := NewProcessor(testConfig(false), fake, nil)
	failures, err := p.Process(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "autoscaling-runinstances.json")}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	if len(fake.applyCalls) != 0 {
		t.Errorf("ASG event must not tag, got %v", fake.applyCalls)
	}
}

func TestMixedBatchPartialFailures(t *testing.T) {
	fake := newFakeTagger()
	// Throttling on GetTags for the multi-instance event: retryable.
	fake.getErrFor = func(ref eventparse.ResourceRef, _ int) error {
		if ref.ID == "i-0aaa1111" {
			return errors.New("Throttling: Rate exceeded")
		}
		return nil
	}
	// Missing resource for the volume event: terminal, not a failure.
	// (Handled by returning NotFound only for the volume ID.)
	origGet := fake.getErrFor
	fake.getErrFor = func(ref eventparse.ResourceRef, attempt int) error {
		if ref.ID == "vol-0c1d2e3f" {
			return tagging.NotFoundf(ref, errors.New("volume not found"))
		}
		return origGet(ref, attempt)
	}
	cfg := testConfig(false)
	cfg.MaxRetries = 1
	p := NewProcessor(cfg, fake, nil)
	msgs := []Message{
		{MessageID: "good-volume", Body: fixture(t, "createvolume.json")},
		{MessageID: "throttled", Body: fixture(t, "runinstances-multi.json")},
		{MessageID: "malformed", Body: "{not json"},
		{MessageID: "db", Body: fixture(t, "createdbinstance.json")},
	}
	failures, err := p.Process(context.Background(), msgs)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(failures) != 1 || failures[0].ItemIdentifier != "throttled" {
		t.Fatalf("failures = %+v, want only [throttled]", failures)
	}
	// The DB event must have been tagged despite the sibling failures.
	if fake.applyCount("orders-db") != 1 {
		t.Errorf("orders-db Apply = %d, want 1", fake.applyCount("orders-db"))
	}
}

func TestThrottlingRecoversWithRetries(t *testing.T) {
	fake := newFakeTagger()
	fake.getErrFor = func(ref eventparse.ResourceRef, attempt int) error {
		if ref.ID == "vol-0c1d2e3f" && attempt <= 2 {
			return errors.New("RequestLimitExceeded: slow down")
		}
		return nil
	}
	p := NewProcessor(testConfig(false), fake, nil) // MaxRetries=2
	failures, err := p.Process(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "createvolume.json")}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	if fake.applyCount("vol-0c1d2e3f") != 1 {
		t.Errorf("Apply = %d, want 1 after retries", fake.applyCount("vol-0c1d2e3f"))
	}
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	fake := newFakeTagger()
	fake.getDelay = 5 * time.Millisecond // widen the race window
	p := NewProcessor(testConfig(false), fake, nil)
	body := fixture(t, "runinstances-multi.json")
	var msgs []Message
	for i := 0; i < 10; i++ {
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("dup-%d", i), Body: body})
	}
	failures, err := p.Process(context.Background(), msgs)
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	if got := fake.applyCount("i-0aaa1111"); got != 1 {
		t.Errorf("i-0aaa1111 Apply = %d, want exactly 1 under duplicate delivery", got)
	}
	if got := fake.applyCount("i-0bbb2222"); got != 1 {
		t.Errorf("i-0bbb2222 Apply = %d, want exactly 1", got)
	}
}

func TestConcurrencyIsBoundedAtFive(t *testing.T) {
	fake := newFakeTagger()
	fake.getDelay = 20 * time.Millisecond
	p := NewProcessor(testConfig(false), fake, nil)
	var msgs []Message
	for i := 0; i < 20; i++ {
		body := fmt.Sprintf(`{"version":"0","id":"evt-%d","account":"111111111111","region":"us-east-1",
			"detail":{"eventName":"RunInstances","awsRegion":"us-east-1",
			"userIdentity":{"type":"IAMUser","userName":"alice"},
			"requestParameters":{"instancesSet":{"items":[{"instanceId":"i-%03d"}]}},
			"responseElements":{"instancesSet":{"items":[{"instanceId":"i-%03d"}]}}}}`, i, i, i)
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("m-%d", i), Body: body})
	}
	if _, err := p.Process(context.Background(), msgs); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := fake.maxInFlight.Load(); got > 5 {
		t.Errorf("max in-flight GetTags = %d, want <= 5", got)
	} else if got < 2 {
		t.Errorf("max in-flight GetTags = %d, expected parallelism", got)
	}
}

func TestCancelledContextReportsAllItems(t *testing.T) {
	fake := newFakeTagger()
	p := NewProcessor(testConfig(false), fake, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failures, err := p.Process(ctx, []Message{{MessageID: "m1", Body: fixture(t, "createvolume.json")}})
	if err == nil {
		t.Fatal("expected context error")
	}
	if len(failures) != 1 || failures[0].ItemIdentifier != "m1" {
		t.Fatalf("failures = %+v", failures)
	}
	if fake.applyCount("vol-0c1d2e3f") != 0 {
		t.Error("cancelled batch must not tag")
	}
}

func TestUnknownAccountIsDroppedNotFailed(t *testing.T) {
	fake := newFakeTagger()
	p := NewProcessor(testConfig(false), fake, nil)
	// Account 999999999999 is not in the environment mapping.
	body := `{"version":"0","id":"evt-unknown","account":"999999999999","region":"us-east-1",
		"detail":{"eventName":"RunInstances","awsRegion":"us-east-1",
		"userIdentity":{"type":"IAMUser","userName":"alice"},
		"requestParameters":{"instancesSet":{"items":[{"instanceId":"i-unknown"}]}},
		"responseElements":{"instancesSet":{"items":[{"instanceId":"i-unknown"}]}}}}`
	failures, err := p.Process(context.Background(), []Message{{MessageID: "m1", Body: body}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("unknown account must be dropped, not batch-failed: failures=%v err=%v", failures, err)
	}
	if fake.applyCount("i-unknown") != 0 {
		t.Error("unknown account must not be tagged")
	}
}

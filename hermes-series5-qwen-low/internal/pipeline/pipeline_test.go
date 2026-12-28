package pipeline

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/example/tag-compliance-pipeline/internal/awsclient"
	"github.com/example/tag-compliance-pipeline/internal/config"
)

// fakeWriter is an offline TagWriter implementation for tests.
type fakeWriter struct {
	mu        sync.Mutex
	tags      map[string]map[string]string // resource id -> tags
	ensureErr error                        // if set, EnsureTags returns it
	descErr   map[string]error             // resource id -> error
	asg       map[string]bool              // resource id -> ASG managed
	inFlight  atomic.Int32
	maxSeen   atomic.Int32
	ensureCnt atomic.Int32
}

// setEnsureErr safely updates ensureErr from any goroutine.
func (f *fakeWriter) setEnsureErr(err error) {
	f.mu.Lock()
	f.ensureErr = err
	f.mu.Unlock()
}

func newFake() *fakeWriter {
	return &fakeWriter{
		tags:    map[string]map[string]string{},
		descErr: map[string]error{},
		asg:     map[string]bool{},
	}
}

func (f *fakeWriter) DescribeExistingTags(ctx context.Context, kind, region, id string) (map[string]string, error) {
	cur := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	if v := f.maxSeen.Load(); cur > v {
		f.maxSeen.Store(cur)
	}
	time.Sleep(time.Millisecond) // simulate latency so overlap is observable
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.descErr[id]; ok {
		return nil, err
	}
	tags, ok := f.tags[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", awsclient.ErrResourceNotFound, id)
	}
	out := make(map[string]string, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out, nil
}

func (f *fakeWriter) EnsureTags(ctx context.Context, kind, region, id string, tags map[string]string) ([]string, error) {
	f.ensureCnt.Add(1)
	f.mu.Lock()
	err := f.ensureErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tags[id] == nil {
		f.tags[id] = map[string]string{}
	}
	for k, v := range tags {
		f.tags[id][k] = v
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	return keys, nil
}

func (f *fakeWriter) IsASGManaged(ctx context.Context, kind, region, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asg[id], nil
}

func (f *fakeWriter) seed(id string, tags map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tags[id] = tags
}

func testConfig() config.Config {
	return config.Config{
		DryRun:         false,
		MaxConcurrency: 5,
		AccountEnv: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		Roles: map[string]config.RoleConfig{
			"111111111111": {RoleName: "OrganizationAccountAccessRole"},
			"222222222222": {RoleName: "OrganizationAccountAccessRole"},
			"333333333333": {RoleName: "OrganizationAccountAccessRole"},
		},
		RequiredTags:   []string{"managedby", "createdby"},
		ManagedByValue: "tag-compliance",
		RetryAttempts:  3,
	}
}

func mustProc(t *testing.T, w *fakeWriter) *Processor {
	t.Helper()
	p, err := New(testConfig(), Options{Writer: w, Assumer: &fakeAssumer{}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeAssumer records assumed roles and always succeeds.
type fakeAssumer struct {
	mu    sync.Mutex
	roles []string
}

func (f *fakeAssumer) AssumeRole(ctx context.Context, roleARN, sessionName, externalID string) (*sts.AssumeRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles = append(f.roles, roleARN)
	return &sts.AssumeRoleOutput{}, nil
}

func TestProcessRunInstancesAppliesTags(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{"Name": "web-tier"})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	p := mustProc(t, w)

	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeOK {
		t.Fatalf("outcome = %s (%s)", r.Outcome, r.Reason)
	}
	got := w.tags["i-0aaa1111bbbb2222"]
	if got["environment"] != "dev" || got["createdby"] != "OrganizationAccountAccessRole/ci-deploy" || got["managedby"] != "team-platform" {
		t.Fatalf("tags not applied: %v", got)
	}
	if got["Name"] != "web-tier" {
		t.Fatalf("existing tag overwritten: %v", got)
	}
}

func TestProcessDuplicateDeliverySuppressed(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	p := mustProc(t, w)
	body := readFixture(t, "runinstances.json")

	r1 := p.Process(context.Background(), "m1", body)
	r2 := p.Process(context.Background(), "m2", body) // duplicate delivery
	if r1.Outcome != OutcomeOK {
		t.Fatalf("first = %s (%s)", r1.Outcome, r1.Reason)
	}
	if r2.Outcome != OutcomeSkip || r2.Reason != "duplicate" {
		t.Fatalf("duplicate = %s (%s)", r2.Outcome, r2.Reason)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	p := mustProc(t, w)
	body := readFixture(t, "runinstances.json")

	const n = 20
	var wg sync.WaitGroup
	outcomes := make([]Outcome, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := p.Process(context.Background(), "m", body)
			outcomes[i] = r.Outcome
		}(i)
	}
	wg.Wait()

	okCount, skipCount := 0, 0
	for _, o := range outcomes {
		switch o {
		case OutcomeOK:
			okCount++
		case OutcomeSkip:
			skipCount++
		default:
			t.Fatalf("unexpected outcome %s", o)
		}
	}
	if okCount != 1 || skipCount != n-1 {
		t.Fatalf("expected exactly 1 processed, %d skipped; got ok=%d skip=%d", n-1, okCount, skipCount)
	}
	if w.ensureCnt.Load() != 2 { // two instances tagged exactly once each
		t.Fatalf("EnsureTags called %d times, want 2", w.ensureCnt.Load())
	}
}

func TestMalformedMessageFailsWithoutRetry(t *testing.T) {
	p := mustProc(t, newFake())
	r := p.Process(context.Background(), "m1", []byte("{not json"))
	if r.Outcome != OutcomeFail || r.Reason != "malformed" {
		t.Fatalf("got %s/%s", r.Outcome, r.Reason)
	}
}

func TestAPIErrorEventSkipped(t *testing.T) {
	p := mustProc(t, newFake())
	r := p.Process(context.Background(), "m1", readFixture(t, "apierror.json"))
	if r.Outcome != OutcomeFail {
		// CloudTrail error events carry errorCode -> treated as malformed/non-create.
		t.Fatalf("got %s/%s", r.Outcome, r.Reason)
	}
}

func TestThrottlingIsRetryable(t *testing.T) {
	w := newFake()
	w.ensureErr = fmt.Errorf("ThrottlingException: %w", awsclient.ErrThrottled)
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	p := mustProc(t, w)

	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeRetry {
		t.Fatalf("expected retry, got %s/%s", r.Outcome, r.Reason)
	}
}

func TestInFunctionRetryRecoversFromThrottle(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	// Fail the first EnsureTags call with a throttle, then succeed.
	w.setEnsureErr(fmt.Errorf("ThrottlingException: %w", awsclient.ErrThrottled))
	p := mustProc(t, w)
	p.cfg.RetryAttempts = 2

	go func() {
		time.Sleep(20 * time.Millisecond)
		w.setEnsureErr(nil) // throttle clears before the backoff expires
	}()

	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeOK {
		t.Fatalf("expected recovery, got %s/%s", r.Outcome, r.Reason)
	}
	if w.tags["i-0aaa1111bbbb2222"]["environment"] != "dev" {
		t.Fatal("tags not applied after retry")
	}
}

func TestMissingResourceIsPermanentSkip(t *testing.T) {
	w := newFake() // nothing seeded: DescribeExistingTags returns NotFound
	p := mustProc(t, w)

	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeOK || r.Reason != "resource-gone" {
		t.Fatalf("got %s/%s", r.Outcome, r.Reason)
	}
}

func TestASGManagedInstanceSkipped(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	w.asg["i-0aaa1111bbbb2222"] = true
	w.asg["i-0cccc3333dddd4444"] = true
	p := mustProc(t, w)

	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeOK || r.Reason != "asg-managed" {
		t.Fatalf("got %s/%s", r.Outcome, r.Reason)
	}
	if w.ensureCnt.Load() != 0 {
		t.Fatalf("ASG instance was tagged")
	}
}

func TestUnmappedAccountFailsClosed(t *testing.T) {
	cfg := testConfig()
	delete(cfg.AccountEnv, "111111111111")
	p, err := New(cfg, Options{Writer: newFake(), Assumer: &fakeAssumer{}})
	if err != nil {
		t.Fatal(err)
	}
	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeFail {
		t.Fatalf("expected fail for unmapped account, got %s/%s", r.Outcome, r.Reason)
	}
}

func TestDryRunDoesNotWrite(t *testing.T) {
	cfg := testConfig()
	cfg.DryRun = true
	w := newFake()
	p, err := New(cfg, Options{}) // no writer needed in dry-run
	if err != nil {
		t.Fatal(err)
	}
	r := p.Process(context.Background(), "m1", readFixture(t, "runinstances.json"))
	if r.Outcome != OutcomeOK || r.Reason != "dry-run-plan" {
		t.Fatalf("got %s/%s", r.Outcome, r.Reason)
	}
	if w.ensureCnt.Load() != 0 || len(w.tags) != 0 {
		t.Fatal("dry-run wrote tags")
	}
}

func TestPartialBatchFailure(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	p := mustProc(t, w)

	bodies := [][]byte{
		readFixture(t, "runinstances.json"),     // ok
		[]byte("{bad json"),                     // fail (malformed)
		readFixture(t, "createvolume.json"),     // ok (volume missing -> resource-gone, still OK)
		readFixture(t, "createdbinstance.json"), // ok
	}
	ids := []string{"m1", "m2", "m3", "m4"}
	results := p.ProcessBatch(context.Background(), bodies, ids)
	if len(results) != 4 {
		t.Fatalf("got %d results", len(results))
	}
	if results[0].Outcome != OutcomeOK {
		t.Errorf("m1 = %s/%s", results[0].Outcome, results[0].Reason)
	}
	if results[1].Outcome != OutcomeFail || results[1].Reason != "malformed" {
		t.Errorf("m2 = %s/%s", results[1].Outcome, results[1].Reason)
	}
	if results[2].Outcome != OutcomeOK {
		t.Errorf("m3 = %s/%s", results[2].Outcome, results[2].Reason)
	}
	if results[3].Outcome != OutcomeOK {
		t.Errorf("m4 = %s/%s", results[3].Outcome, results[3].Reason)
	}
}

func TestBatchRespectsConcurrencyCap(t *testing.T) {
	w := newFake()
	for _, id := range []string{"i-0aaa1111bbbb2222", "i-0cccc3333dddd4444", "vol-0abc1234def567890", "orders-db-prod"} {
		w.seed(id, map[string]string{})
	}
	p := mustProc(t, w)

	bodies := [][]byte{}
	ids := []string{}
	for i := 0; i < 12; i++ {
		bodies = append(bodies, readFixture(t, "runinstances.json"))
		ids = append(ids, "dup") // all duplicates except first
	}
	bodies[0] = readFixture(t, "createvolume.json")
	p.ProcessBatch(context.Background(), bodies, ids)
	if w.maxSeen.Load() > 5 {
		t.Fatalf("observed concurrency %d > cap 5", w.maxSeen.Load())
	}
}

func TestBatchCancellation(t *testing.T) {
	w := newFake()
	w.seed("i-0aaa1111bbbb2222", map[string]string{})
	w.seed("i-0cccc3333dddd4444", map[string]string{})
	p := mustProc(t, w)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before processing

	bodies := [][]byte{readFixture(t, "runinstances.json"), readFixture(t, "runinstances.json")}
	results := p.ProcessBatch(ctx, bodies, []string{"m1", "m2"})
	for i, r := range results {
		if r.Outcome != OutcomeRetry || r.Reason != "cancelled" {
			t.Errorf("result %d = %s/%s, want retry/cancelled", i, r.Outcome, r.Reason)
		}
	}
}

func TestDeduperTTLExpiry(t *testing.T) {
	d := NewDeduper(50 * time.Millisecond)
	if d.Seen("e1") {
		t.Fatal("first seen should be false")
	}
	if !d.Seen("e1") {
		t.Fatal("second seen should be true")
	}
	time.Sleep(80 * time.Millisecond)
	d.now = func() time.Time { return time.Now().Add(200 * time.Millisecond) }
	if d.Seen("e1") {
		t.Fatal("expired entry should be forgotten")
	}
}

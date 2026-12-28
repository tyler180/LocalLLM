package pipeline

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tagging"
)

// --- fakes -----------------------------------------------------------------

type fakeClient struct {
	mu        sync.Mutex
	applied   map[string][]tagging.TagSet
	getErr    map[string]error // resource id -> error on GetTags
	applyErr  map[string]error // resource id -> error on ApplyTags
	inFlight  atomic.Int32
	maxSeen   atomic.Int32
	applyHold chan struct{} // if non-nil, each ApplyTags waits on it
}

func newFake() *fakeClient {
	return &fakeClient{
		applied:  map[string][]tagging.TagSet{},
		getErr:   map[string]error{},
		applyErr: map[string]error{},
	}
}

func (f *fakeClient) GetTags(_ context.Context, r events.ResourceRef) (tagging.TagSet, error) {
	f.mu.Lock()
	err := f.getErr[r.ID]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return tagging.TagSet{}, nil // resource exists, no tags yet
}

func (f *fakeClient) ApplyTags(_ context.Context, r events.ResourceRef, tags tagging.TagSet) error {
	cur := f.inFlight.Add(1)
	for {
		m := f.maxSeen.Load()
		if cur <= m || f.maxSeen.CompareAndSwap(m, cur) {
			break
		}
	}
	defer f.inFlight.Add(-1)
	if f.applyHold != nil {
		<-f.applyHold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.applyErr[r.ID]; err != nil {
		return err
	}
	f.applied[r.ID] = append(f.applied[r.ID], tags)
	return nil
}

type fakeResolver struct {
	mu      sync.Mutex
	clients map[string]tagging.TagClient
	def     tagging.TagClient
}

func newResolver(def tagging.TagClient) *fakeResolver {
	return &fakeResolver{clients: map[string]tagging.TagClient{}, def: def}
}

func (r *fakeResolver) Resolve(_ context.Context, res events.ResourceRef) (tagging.TagClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.clients[res.Account]; ok {
		return c, nil
	}
	return r.def, nil
}

type captureSink struct {
	mu   sync.Mutex
	regs []AuditRecord
}

func (s *captureSink) Emit(_ context.Context, rec AuditRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.regs = append(s.regs, rec)
}

// --- helpers ----------------------------------------------------------------

func testCfg(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		EnvironmentByAccount:     map[string]string{"111111111111": "dev", "333333333333": "prod"},
		AllowedEnvironments:      []string{"dev", "qa", "prod"},
		AllowedCrossAccountRoles: []string{"arn:aws:iam::333333333333:role/TagComplianceRole"},
		CrossAccountRoleName:     "TagComplianceRole",
		DefaultManagedBy:         "platform-team",
		DryRun:                   false,
		MaxConcurrency:           5,
		SkipASGManaged:           true,
		HomeAccount:              "111111111111",
	}
}

func newHandler(t *testing.T, cfg *config.Config, fc tagging.TagClient) (*Handler, *captureSink) {
	t.Helper()
	sink := &captureSink{}
	res := newResolver(fc)
	h := NewHandler(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), sink, res)
	return h, sink
}

func runInstancesBody(eventID string, instances ...string) []byte {
	items := ""
	for i, id := range instances {
		if i > 0 {
			items += ","
		}
		items += `{"instanceId":"` + id + `"}`
	}
	return []byte(`{
		"eventVersion":"1.09",
		"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/dev","accountId":"111111111111"},
		"eventName":"RunInstances",
		"awsRegion":"us-east-1",
		"responseElements":{"instancesSet":{"items":[` + items + `]}},
		"eventID":"` + eventID + `"
	}`)
}

// --- tests -------------------------------------------------------------------

func TestProcessBatchMixedSuccessAndFailure(t *testing.T) {
	fc := newFake()
	// i-bad will fail on apply with a permanent (non-throttle) error.
	fc.applyErr["i-bad"] = errors.New("AccessDenied")

	h, sink := newHandler(t, testCfg(t), fc)

	bodies := [][]byte{
		runInstancesBody("e1", "i-good1", "i-good2"), // multi-instance success
		runInstancesBody("e2", "i-bad"),              // apply fails -> still acked (logged), not retried
		[]byte(`{not json`),                          // malformed -> acked
	}
	ids := []string{"m1", "m2", "m3"}

	results := h.ProcessBatch(context.Background(), ids, bodies)
	if len(results) != 3 {
		t.Fatalf("results = %d", len(results))
	}
	if results[0].Status != StatusProcessed || results[0].ResourcesTagged != 2 {
		t.Errorf("m1: %+v", results[0])
	}
	if results[1].Status != StatusProcessed {
		// Permanent apply failure: acked to avoid redelivery storm; surfaced via logs/audit.
		t.Errorf("m2 should be acked on permanent error: %+v", results[1])
	}
	if results[2].Status != StatusProcessed {
		t.Errorf("m3 malformed should be acked: %+v", results[2])
	}
	if len(sink.regs) != 3 {
		t.Errorf("audit records = %d", len(sink.regs))
	}
	// The two good instances must have been tagged.
	fc.mu.Lock()
	g1, g2 := len(fc.applied["i-good1"]), len(fc.applied["i-good2"])
	fc.mu.Unlock()
	if g1 != 1 || g2 != 1 {
		t.Errorf("expected each good instance tagged once: %d %d", g1, g2)
	}
}

func TestProcessBatchThrottleIsRetry(t *testing.T) {
	fc := newFake()
	fc.applyErr["i-throttled"] = errors.New("ThrottlingException: rate exceeded")

	h, _ := newHandler(t, testCfg(t), fc)
	results := h.ProcessBatch(context.Background(), []string{"m1"}, [][]byte{runInstancesBody("e1", "i-throttled")})
	if results[0].Status != StatusRetry {
		t.Errorf("throttle must map to RETRY: %+v", results[0])
	}
}

func TestProcessBatchConcurrentDuplicateDelivery(t *testing.T) {
	fc := newFake()
	h, _ := newHandler(t, testCfg(t), fc)

	// Same eventID delivered 8 times concurrently (SQS at-least-once).
	const n = 8
	body := runInstancesBody("dup-event", "i-dup")
	ids := make([]string, n)
	bodies := make([][]byte, n)
	for i := 0; i < n; i++ {
		ids[i] = string(rune('A' + i))
		bodies[i] = body
	}

	results := h.ProcessBatch(context.Background(), ids, bodies)
	var suppressed int
	for _, r := range results {
		if r.Status != StatusProcessed {
			t.Errorf("duplicate delivery should be acked: %+v", r)
		}
		if r.Reason == "duplicate event suppressed" {
			suppressed++
		}
	}
	if suppressed != n-1 {
		t.Errorf("expected %d suppressed, got %d", n-1, suppressed)
	}
	fc.mu.Lock()
	applies := len(fc.applied["i-dup"])
	fc.mu.Unlock()
	if applies != 1 {
		t.Errorf("resource must be tagged exactly once across duplicate deliveries, got %d", applies)
	}
}

func TestProcessBatchRespectsConcurrencyLimit(t *testing.T) {
	fc := newFake()
	fc.applyHold = make(chan struct{})
	cfg := testCfg(t)
	cfg.MaxConcurrency = 3
	h, _ := newHandler(t, cfg, fc)

	// 10 messages, each tagging 1 instance; release applies only after
	// we've observed the concurrency cap.
	var ids []string
	var bodies [][]byte
	for i := 0; i < 10; i++ {
		ids = append(ids, string(rune('a'+i)))
		bodies = append(bodies, runInstancesBody(string(rune('e'+i)), "i-x"+string(rune('a'+i))))
	}

	done := make(chan []MessageResult)
	go func() {
		done <- h.ProcessBatch(context.Background(), ids, bodies)
	}()

	// Wait until we've sampled max in-flight; then release.
	for i := 0; i < 200 && fc.maxSeen.Load() < 2; i++ {
		// spin briefly
	}
	close(fc.applyHold)
	results := <-done
	if fc.maxSeen.Load() > 3 {
		t.Errorf("concurrency cap violated: max in-flight = %d", fc.maxSeen.Load())
	}
	for _, r := range results {
		if r.Status != StatusProcessed {
			t.Errorf("unexpected status: %+v", r)
		}
	}
}

func TestProcessBatchCancellation(t *testing.T) {
	fc := newFake()
	h, _ := newHandler(t, testCfg(t), fc)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before processing

	ids := []string{"m1", "m2"}
	bodies := [][]byte{runInstancesBody("e1", "i-1"), runInstancesBody("e2", "i-2")}
	results := h.ProcessBatch(ctx, ids, bodies)
	for i, r := range results {
		if r.Status != StatusRetry {
			t.Errorf("cancelled message %d should be RETRY (redelivered), got %+v", i, r)
		}
	}
}

func TestProcessBatchFailedAPIcallAcked(t *testing.T) {
	fc := newFake()
	h, _ := newHandler(t, testCfg(t), fc)
	body, _ := os.ReadFile("../../testdata/failed_call.json")
	results := h.ProcessBatch(context.Background(), []string{"m1"}, [][]byte{body})
	if results[0].Status != StatusProcessed {
		t.Errorf("failed API call must be acked: %+v", results[0])
	}
}

func TestProcessBatchUnknownAccountViolation(t *testing.T) {
	fc := newFake()
	h, _ := newHandler(t, testCfg(t), fc)
	body, _ := os.ReadFile("../../testdata/unknown_account.json")
	results := h.ProcessBatch(context.Background(), []string{"m1"}, [][]byte{body})
	if results[0].Status != StatusProcessed {
		t.Errorf("unknown account should be acked with violation: %+v", results[0])
	}
	var hasUnknown bool
	for _, v := range results[0].Violations {
		if v.Kind == tagging.ViolationUnknownAccount {
			hasUnknown = true
		}
	}
	if !hasUnknown {
		t.Errorf("expected UNKNOWN_ACCOUNT violation: %+v", results[0].Violations)
	}
}

func TestProcessBatchDryRunDoesNotApply(t *testing.T) {
	fc := newFake()
	cfg := testCfg(t)
	cfg.DryRun = true
	h, _ := newHandler(t, cfg, fc)
	results := h.ProcessBatch(context.Background(), []string{"m1"}, [][]byte{runInstancesBody("e1", "i-1")})
	if results[0].Status != StatusProcessed {
		t.Errorf("dry-run should process: %+v", results[0])
	}
	fc.mu.Lock()
	n := len(fc.applied)
	fc.mu.Unlock()
	if n != 0 {
		t.Error("dry-run must not call ApplyTags")
	}
}

func TestDedupCacheTTL(t *testing.T) {
	// Zero TTL: nothing is retained, so every record wins.
	c := NewDedupCache(0)
	if !c.CheckAndRecord("k") {
		t.Fatal("first record should win")
	}
	if !c.CheckAndRecord("k") {
		t.Fatal("with zero TTL the key must be treated as expired (record wins again)")
	}
	if c.Seen("k") {
		t.Fatal("Seen must not report a zero-TTL key")
	}

	// Positive TTL: second record loses; key visible via Seen.
	c2 := NewDedupCache(time.Hour)
	if !c2.CheckAndRecord("k") {
		t.Fatal("first record should win")
	}
	if c2.CheckAndRecord("k") {
		t.Fatal("second record must lose")
	}
	if !c2.Seen("k") {
		t.Fatal("Seen must report the key within TTL")
	}
}

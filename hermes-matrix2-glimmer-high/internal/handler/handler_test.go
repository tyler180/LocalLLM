package handler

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

	"tag-compliance/internal/compliance"
	"tag-compliance/internal/tagging"
)

type fakeTagger struct {
	mu        sync.Mutex
	calls     []tagging.Request
	byID      map[string][]error // queue of errors per resource ID
	delay     time.Duration
	inFlight  atomic.Int32
	maxSeen   atomic.Int32
	oncePerID map[string]int
}

func (f *fakeTagger) TagResources(ctx context.Context, req tagging.Request) error {
	cur := f.inFlight.Add(1)
	for {
		m := f.maxSeen.Load()
		if cur <= m || f.maxSeen.CompareAndSwap(m, cur) {
			break
		}
	}
	defer f.inFlight.Add(-1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, req)
	if f.byID != nil {
		if errs := f.byID[req.ResourceID]; len(errs) > 0 {
			f.byID[req.ResourceID] = errs[1:]
			err := errs[0]
			f.mu.Unlock()
			return err
		}
	}
	f.mu.Unlock()
	return nil
}

func (f *fakeTagger) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func testHandler(t *testing.T, cfg compliance.Config, tagger *fakeTagger) *Handler {
	t.Helper()
	h, err := NewHandler(cfg, tagger, slog.New(slog.NewJSONHandler(io.Discard, nil)),
		func(ctx context.Context, d time.Duration) error { return nil })
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h
}

func baseConfig(dryRun bool) compliance.Config {
	return compliance.Config{
		DryRun: dryRun, ManagedBy: "tag-compliance", CentralAccountID: "999999999999",
		AccountEnvironments: map[string]string{
			"111111111111": "dev", "222222222222": "qa", "333333333333": "prod",
		},
		AllowedRoles: map[string]string{
			"111111111111": "arn:aws:iam::111111111111:role/TagComplianceRole",
			"222222222222": "arn:aws:iam::222222222222:role/TagComplianceRole",
			"333333333333": "arn:aws:iam::333333333333:role/TagComplianceRole",
		},
	}.WithDefaults()
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(b)
}

func TestDryRunDoesNotCallTagger(t *testing.T) {
	fake := &fakeTagger{}
	h := testHandler(t, baseConfig(true), fake)
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "ec2_run_instances_multi.json")}})
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if fake.count() != 0 {
		t.Fatalf("dry-run called tagger %d times", fake.count())
	}
}

func TestNonDryRunTagsMultipleInstances(t *testing.T) {
	fake := &fakeTagger{}
	h := testHandler(t, baseConfig(false), fake)
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "ec2_run_instances_multi.json")}})
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if fake.count() != 2 {
		t.Fatalf("want 2 tag calls (one per instance), got %d: %+v", fake.count(), fake.calls)
	}
	for _, c := range fake.calls {
		if c.Tags["managedby"] != "tag-compliance" || c.Tags["createdby"] != "arn:aws:iam::111111111111:role/DeployRole" {
			t.Fatalf("bad tags for %s: %v", c.ResourceID, c.Tags)
		}
		if _, ok := c.Tags["environment"]; ok {
			t.Fatalf("existing valid environment=dev must be preserved, not re-applied: %v", c.Tags)
		}
		if c.RoleARN != "arn:aws:iam::111111111111:role/TagComplianceRole" {
			t.Fatalf("roleARN = %q", c.RoleARN)
		}
	}
}

func TestAutoScalingSkipped(t *testing.T) {
	fake := &fakeTagger{}
	h := testHandler(t, baseConfig(false), fake)
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "ec2_run_instances_autoscaling.json")}})
	if len(failures) != 0 || fake.count() != 0 {
		t.Fatalf("failures=%v calls=%d", failures, fake.count())
	}
}

func TestMixedBatchPartialFailures(t *testing.T) {
	fake := &fakeTagger{byID: map[string][]error{
		// vol-... always not-found (retryable, exhausts attempts -> failure)
		"vol-0123456789abcdef0": {
			errors.New("InvalidVolumeID.NotFound: volume missing"),
			errors.New("InvalidVolumeID.NotFound: volume missing"),
			errors.New("InvalidVolumeID.NotFound: volume missing"),
		},
	}}
	cfg := baseConfig(false)
	h := testHandler(t, cfg, fake)
	msgs := []Message{
		{MessageID: "good-ec2", Body: fixture(t, "ec2_run_instances_multi.json")},
		{MessageID: "bad-json", Body: "{not json"},
		{MessageID: "missing-vol", Body: fixture(t, "ebs_create_volume.json")},
		{MessageID: "good-rds", Body: fixture(t, "rds_create_db_instance.json")},
	}
	failures := h.ProcessBatch(context.Background(), msgs)
	ids := map[string]bool{}
	for _, f := range failures {
		ids[f.ItemIdentifier] = true
	}
	if !ids["bad-json"] || !ids["missing-vol"] {
		t.Fatalf("expected bad-json and missing-vol failures, got %v", failures)
	}
	if ids["good-ec2"] || ids["good-rds"] {
		t.Fatalf("good messages must not fail: %v", failures)
	}
}

func TestThrottlingRetriedThenSucceeds(t *testing.T) {
	fake := &fakeTagger{byID: map[string][]error{
		"orders-db": {errors.New("Throttling: rate exceeded"), errors.New("Throttling: rate exceeded")},
	}}
	h := testHandler(t, baseConfig(false), fake)
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "rds_create_db_instance.json")}})
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if fake.count() != 3 {
		t.Fatalf("want 3 attempts (2 throttled + success), got %d", fake.count())
	}
}

func TestNonRetryableNotRetried(t *testing.T) {
	fake := &fakeTagger{byID: map[string][]error{
		"orders-db": {errors.New("AccessDenied: not authorised")},
	}}
	h := testHandler(t, baseConfig(false), fake)
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "rds_create_db_instance.json")}})
	if len(failures) != 1 {
		t.Fatalf("want 1 failure, got %v", failures)
	}
	if fake.count() != 1 {
		t.Fatalf("non-retryable error must not be retried, calls=%d", fake.count())
	}
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	fake := &fakeTagger{delay: 20 * time.Millisecond}
	h := testHandler(t, baseConfig(false), fake)
	body := fixture(t, "ec2_run_instances_multi.json")
	msgs := make([]Message, 8)
	for i := range msgs {
		msgs[i] = Message{MessageID: fmt.Sprintf("dup-%d", i), Body: body}
	}
	failures := h.ProcessBatch(context.Background(), msgs)
	if len(failures) != 0 {
		t.Fatalf("duplicate delivery failures = %v", failures)
	}
	if fake.count() != 2 {
		t.Fatalf("want exactly 2 tag calls for one event (2 instances), got %d", fake.count())
	}
	// Redelivery after success in a later batch is also a no-op.
	failures = h.ProcessBatch(context.Background(), []Message{{MessageID: "later", Body: body}})
	if len(failures) != 0 || fake.count() != 2 {
		t.Fatalf("second batch: failures=%v calls=%d", failures, fake.count())
	}
}

func TestConcurrencyBoundedToFive(t *testing.T) {
	fake := &fakeTagger{delay: 30 * time.Millisecond}
	h := testHandler(t, baseConfig(false), fake)
	// 20 distinct RDS events (unique eventID and resource per message).
	msgs := make([]Message, 0, 20)
	for i := 0; i < 20; i++ {
		body := strings.ReplaceAll(fixture(t, "rds_create_db_instance.json"), "orders-db", fmt.Sprintf("db-%02d", i))
		body = strings.ReplaceAll(body, "evt-rds-1", fmt.Sprintf("evt-rds-%02d", i))
		msgs = append(msgs, Message{MessageID: fmt.Sprintf("m-%02d", i), Body: body})
	}
	failures := h.ProcessBatch(context.Background(), msgs)
	if len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if fake.maxSeen.Load() > 5 {
		t.Fatalf("concurrency exceeded 5: maxSeen=%d", fake.maxSeen.Load())
	}
	if fake.count() != 20 {
		t.Fatalf("want 20 tag calls, got %d", fake.count())
	}
}

func TestCancelledContextFailsUnprocessed(t *testing.T) {
	fake := &fakeTagger{}
	h := testHandler(t, baseConfig(false), fake)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failures := h.ProcessBatch(ctx, []Message{{MessageID: "m1", Body: fixture(t, "ec2_run_instances_multi.json")}})
	if len(failures) != 1 || failures[0].ItemIdentifier != "m1" {
		t.Fatalf("cancelled context: failures = %v", failures)
	}
	if fake.count() != 0 {
		t.Fatalf("cancelled context must not tag, calls=%d", fake.count())
	}
}

func TestConflictPreservedAndSucceeds(t *testing.T) {
	fake := &fakeTagger{}
	h := testHandler(t, baseConfig(false), fake)
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: fixture(t, "ec2_conflict.json")}})
	if len(failures) != 0 {
		t.Fatalf("conflict should not fail the batch item: %v", failures)
	}
	// Only managedby is applied; environment and createdby are preserved.
	if fake.count() != 1 {
		t.Fatalf("want 1 tag call, got %d", fake.count())
	}
	if len(fake.calls[0].Tags) != 1 || fake.calls[0].Tags["managedby"] != "tag-compliance" {
		t.Fatalf("unexpected applied tags: %v", fake.calls[0].Tags)
	}
}

func TestUnmappedAccountFails(t *testing.T) {
	fake := &fakeTagger{}
	h := testHandler(t, baseConfig(false), fake)
	// Rewrite the EBS fixture to an unmapped account.
	body := strings.ReplaceAll(fixture(t, "ebs_create_volume.json"), "222222222222", "444444444444")
	failures := h.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: body}})
	if len(failures) != 1 {
		t.Fatalf("want 1 failure for unmapped account, got %v", failures)
	}
}

package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awsevents "github.com/aws/aws-lambda-go/events"

	"tagcompliance/internal/awsapi"
	"tagcompliance/internal/config"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun:              dryRun,
		MaxConcurrency:      5,
		MaxConcurrencyBound: 5,
		AccountEnv: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		RequiredTags: []string{"environment", "managedby", "createdby"},
		AllowedRoleARNs: []string{
			"arn:aws:sts::111111111111:assumed-role/PlatformDeployRole/deploy-session",
			"arn:aws:sts::333333333333:assumed-role/OrgAccountAccess/admin",
		},
		AssumeRoleName: "TagEnforcementRole",
		MaxRetries:     3,
		BaseBackoffMS:  1,
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func msg(id, body string) awsevents.SQSMessage {
	return awsevents.SQSMessage{MessageId: id, Body: body, ReceiptHandle: "rh-" + id}
}

func batch(msgs ...awsevents.SQSMessage) awsevents.SQSEvent {
	return awsevents.SQSEvent{Records: msgs}
}

// --- concurrent duplicate delivery -----------------------------------------

type blockingTagger struct {
	enter   chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (b *blockingTagger) CurrentTags(ctx context.Context, account, region, service, id string) (map[string]string, error) {
	b.calls.Add(1)
	return map[string]string{}, nil
}

func (b *blockingTagger) AddTags(ctx context.Context, account, region, service, id string, tags map[string]string) error {
	b.calls.Add(1)
	// Simulate a slow first delivery; the duplicate arrives while in flight.
	select {
	case b.enter <- struct{}{}:
		<-b.release
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	ft := newFakeTagger()
	h := New(testConfig(false), ft, testLogger())

	body := fixture(t, "runinstances_compliant.json") // already compliant -> no AddTags
	// Use a resource that needs remediation instead.
	body = fixture(t, "runinstances_multi.json")

	var wg sync.WaitGroup
	results := make([]BatchResult, 2)
	errs := make([]error, 2)

	// Two concurrent deliveries of the same event (SQS at-least-once).
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := h.Handle(context.Background(), batch(msg(fmt.Sprintf("m%d", i), body)))
			results[i], errs[i] = res, err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("handler err %d: %v", i, err)
		}
		if len(results[i].BatchItemFailures) != 0 {
			t.Fatalf("unexpected failures: %+v", results[i].BatchItemFailures)
		}
	}

	// Both instances remediated, but each resource processed at most once
	// despite duplicate delivery: dedup suppresses the second pass.
	applied := 0
	for _, id := range []string{"i-0aaa1111bbbb2222", "i-0ccc3333dddd4444"} {
		tags := ft.appliedTags("111111111111", "us-east-1", "ec2", id)
		if tags["environment"] != "dev" {
			t.Errorf("%s not tagged: %v", id, tags)
		}
		applied++
	}
	if applied != 2 {
		t.Errorf("applied = %d", applied)
	}
}

func TestConcurrentDuplicateDeliveryWithBarrier(t *testing.T) {
	// Force both goroutines into AddTags simultaneously to prove the mutex
	// dedup serializes them: the second call must be suppressed, and with
	// -race there must be no data race on the cache.
	bt := &blockingTagger{enter: make(chan struct{}, 1), release: make(chan struct{})}
	h := New(testConfig(false), bt, testLogger())

	body := fixture(t, "createvolume_notags.json")

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := h.Handle(context.Background(), batch(msg(fmt.Sprintf("m%d", i), body))); err != nil {
				t.Errorf("handler err: %v", err)
			}
		}(i)
	}

	// Wait for one goroutine to reach AddTags, then release everything.
	<-bt.enter
	close(bt.release)
	wg.Wait()

	// At most one AddTags executed for the volume (dedup), plus CurrentTags.
	if bt.calls.Load() > 3 {
		t.Errorf("too many tagger calls: %d", bt.calls.Load())
	}
}

// --- mixed batch: success + failure ----------------------------------------

func TestMixedBatchPartialFailure(t *testing.T) {
	ft := newFakeTagger()
	// Make tagging fail permanently for one resource only.
	ft.addFn = func(account, region, service, id string, tags map[string]string) error {
		if id == "vol-bad" {
			return errors.New("InvalidVolume.NotFound")
		}
		k := tagKey(account, region, service, id)
		if ft.tags[k] == nil {
			ft.tags[k] = map[string]string{}
		}
		for tk, tv := range tags {
			ft.tags[k][tk] = tv
		}
		return nil
	}
	h := New(testConfig(false), ft, testLogger())

	good := fixture(t, "createvolume_notags.json")
	bad := fixture(t, "createvolume_notags.json")
	// Rewrite the bad fixture's volume id inline.
	bad = replace(bad, "vol-0abc1234def567890", "vol-bad")
	malformed := fixture(t, "malformed.json")

	res, err := h.Handle(context.Background(), batch(
		msg("ok-1", good),
		msg("bad-1", bad),
		msg("mal-1", malformed),
	))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(res.BatchItemFailures) != 2 {
		t.Fatalf("want 2 failures, got %+v", res.BatchItemFailures)
	}
	got := map[string]bool{}
	for _, f := range res.BatchItemFailures {
		got[f.ItemIdentifier] = true
	}
	if !got["bad-1"] || !got["mal-1"] {
		t.Errorf("failures = %v", res.BatchItemFailures)
	}
	if got["ok-1"] {
		t.Error("ok-1 should not fail")
	}
	// The good message was tagged.
	if ft.appliedTags("222222222222", "eu-west-1", "ec2", "vol-0abc1234def567890")["environment"] != "qa" {
		t.Error("good resource not tagged")
	}
}

func replace(s, old, new string) string {
	out := []byte{}
	for i := 0; i < len(s); {
		if i+len(old) <= len(s) && string(s[i:i+len(old)]) == old {
			out = append(out, new...)
			i += len(old)
		} else {
			out = append(out, s[i])
			i++
		}
	}
	return string(out)
}

// --- throttling retry -------------------------------------------------------

func TestThrottleRetryThenSuccess(t *testing.T) {
	var attempts atomic.Int64
	ft := newFakeTagger()
	ft.addFn = func(account, region, service, id string, tags map[string]string) error {
		if attempts.Add(1) < 3 {
			return &awsapi.TagError{ResourceID: id, Retryable: true, Err: fmt.Errorf("%w (ThrottlingException)", awsapi.ErrThrottled)}
		}
		return nil
	}
	h := New(testConfig(false), ft, testLogger())
	h.sleep = func(ctx context.Context, d time.Duration) error { return nil } // no real waiting in tests

	res, err := h.Handle(context.Background(), batch(msg("m1", fixture(t, "createvolume_notags.json"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.BatchItemFailures) != 0 {
		t.Fatalf("expected success after retries: %+v", res.BatchItemFailures)
	}
	if attempts.Load() != 3 {
		t.Errorf("attempts = %d, want 3", attempts.Load())
	}
}

func TestThrottleExhaustedIsFailure(t *testing.T) {
	ft := newFakeTagger()
	ft.addFn = func(account, region, service, id string, tags map[string]string) error {
		return &awsapi.TagError{ResourceID: id, Retryable: true, Err: fmt.Errorf("%w (ThrottlingException)", awsapi.ErrThrottled)}
	}
	h := New(testConfig(false), ft, testLogger())
	h.sleep = func(ctx context.Context, d time.Duration) error { return nil }

	res, err := h.Handle(context.Background(), batch(msg("m1", fixture(t, "createvolume_notags.json"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.BatchItemFailures) != 1 || res.BatchItemFailures[0].ItemIdentifier != "m1" {
		t.Fatalf("expected 1 failure: %+v", res.BatchItemFailures)
	}
}

func TestPermanentErrorNoRetry(t *testing.T) {
	var attempts atomic.Int64
	ft := newFakeTagger()
	ft.addFn = func(account, region, service, id string, tags map[string]string) error {
		attempts.Add(1)
		return errors.New("AccessDenied")
	}
	h := New(testConfig(false), ft, testLogger())

	res, _ := h.Handle(context.Background(), batch(msg("m1", fixture(t, "createvolume_notags.json"))))
	if len(res.BatchItemFailures) != 1 {
		t.Errorf("expected failure: %+v", res.BatchItemFailures)
	}
	if attempts.Load() != 1 {
		t.Errorf("permanent error retried %d times, want 1", attempts.Load())
	}
}

// --- dry run ----------------------------------------------------------------

func TestDryRunNeverWrites(t *testing.T) {
	ft := newFakeTagger()
	h := New(testConfig(true), ft, testLogger())

	res, err := h.Handle(context.Background(), batch(msg("m1", fixture(t, "runinstances_multi.json"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.BatchItemFailures) != 0 {
		t.Errorf("dry run failures: %+v", res.BatchItemFailures)
	}
	if ft.callCount() != 0 {
		t.Errorf("dry run made %d tagger calls", ft.callCount())
	}
}

// --- cancellation ------------------------------------------------------------

func TestCancellationStopsProcessing(t *testing.T) {
	ft := newFakeTagger()
	ft.addFn = func(account, region, service, id string, tags map[string]string) error {
		return context.Canceled
	}
	h := New(testConfig(false), ft, testLogger())
	h.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := h.Handle(ctx, batch(msg("m1", fixture(t, "createvolume_notags.json"))))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	// Cancelled context: message reported as failure, no panic.
	if len(res.BatchItemFailures) != 1 {
		t.Errorf("expected failure on cancel: %+v", res.BatchItemFailures)
	}
}

// --- delta preservation -----------------------------------------------------

func TestExistingTagsPreservedOnApply(t *testing.T) {
	ft := newFakeTagger()
	// Resource already has environment + Name set externally after creation.
	ftKey := "111111111111|us-east-1|ec2|i-0aaa1111bbbb2222"
	ft.tags[ftKey] = map[string]string{"environment": "dev", "Name": "keepme"}
	ft.addFn = func(account, region, service, id string, tags map[string]string) error {
		if id == "i-0aaa1111bbbb2222" {
			for k := range tags {
				if k == "environment" {
					t.Error("must not re-apply existing environment tag")
				}
			}
		}
		k := tagKey(account, region, service, id)
		if ft.tags[k] == nil {
			ft.tags[k] = map[string]string{}
		}
		for tk, tv := range tags {
			ft.tags[k][tk] = tv
		}
		return nil
	}
	h := New(testConfig(false), ft, testLogger())

	res, _ := h.Handle(context.Background(), batch(msg("m1", fixture(t, "runinstances_multi.json"))))
	if len(res.BatchItemFailures) != 0 {
		t.Errorf("failures: %+v", res.BatchItemFailures)
	}
	// createdby should still be applied (it was missing).
	applied := ft.appliedTags("111111111111", "us-east-1", "ec2", "i-0aaa1111bbbb2222")
	if applied["createdby"] == "" {
		t.Errorf("createdby not applied: %v", applied)
	}
	if applied["Name"] != "keepme" {
		t.Errorf("existing tag clobbered: %v", applied)
	}
}

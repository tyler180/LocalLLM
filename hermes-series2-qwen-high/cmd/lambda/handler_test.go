package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/aws"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/dedup"
	"github.com/example/tag-compliance-pipeline/internal/processor"
)

// ---------------------------------------------------------------------------
// fakes (same shapes as the processor package fakes, kept local so the
// handler can be tested without AWS)
// ---------------------------------------------------------------------------

type blockingLister struct {
	release  chan struct{}
	inFlight int32
	maxSeen  int32
	calls    int32
}

func (b *blockingLister) ListCreatedResources(_ context.Context, _, _, _ string, responseElements map[string]any) ([]aws.ResourceRef, error) {
	atomic.AddInt32(&b.calls, 1)
	cur := atomic.AddInt32(&b.inFlight, 1)
	for {
		max := atomic.LoadInt32(&b.maxSeen)
		if cur <= max || atomic.CompareAndSwapInt32(&b.maxSeen, max, cur) {
			break
		}
	}
	<-b.release
	atomic.AddInt32(&b.inFlight, -1)

	set, _ := responseElements["instancesSet"].(map[string]any)
	items, _ := set["items"].([]any)
	var refs []aws.ResourceRef
	for _, item := range items {
		m, _ := item.(map[string]any)
		if id, _ := m["instanceId"].(string); id != "" {
			refs = append(refs, aws.ResourceRef{Service: "ec2", ID: id, Region: "us-east-1", Account: "111111111111"})
		}
	}
	return refs, nil
}

type recordingTagger struct {
	mu      sync.Mutex
	applied map[string][]aws.Tag
	failIDs map[string]error
}

func newRecordingTagger() *recordingTagger {
	return &recordingTagger{applied: map[string][]aws.Tag{}, failIDs: map[string]error{}}
}

func (r *recordingTagger) ApplyTags(_ context.Context, _, _, _ string, ids []string, tags []aws.Tag) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		if err, ok := r.failIDs[id]; ok {
			return err
		}
	}
	for _, id := range ids {
		r.applied[id] = append(r.applied[id], tags...)
	}
	return nil
}

type throttleErr struct{}

func (throttleErr) Error() string { return "ThrottlingException: Rate exceeded" }
func (throttleErr) Code() string  { return "ThrottlingException" }

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func testCfg(t *testing.T, enforce bool) config.Config {
	t.Helper()
	cfg, err := config.LoadFromMap(map[string]string{
		"TAG_ACCOUNT_ENVIRONMENTS": `{"111111111111":"dev"}`,
		"TAG_MANAGEDBY":            "tag-compliance-pipeline",
		"TAG_MAX_CONCURRENCY":      "5",
	})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.DryRun = !enforce
	return cfg
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func newEngineFor(t *testing.T, cfg config.Config, lister aws.Lister, tagger aws.Tagger) *processor.Engine {
	t.Helper()
	return processor.New(cfg, lister, tagger, dedup.New(time.Hour, 1000, nil), processor.Options{
		MaxRetries: 1,
		Backoff:    time.Millisecond,
		Logger:     quietLogger(),
	})
}

func eventBody(id, instanceID string) string {
	return fmt.Sprintf(`{
		"id": %q,
		"detail-type": "AWS API Call via CloudTrail",
		"account": "111111111111",
		"region": "us-east-1",
		"detail": {
			"eventName": "RunInstances",
			"awsRegion": "us-east-1",
			"eventID": %q,
			"userIdentity": {"type": "IAMUser", "arn": "arn:aws:iam::111111111111:user/u", "accountId": "111111111111"},
			"responseElements": {"instancesSet": {"items": [{"instanceId": %q}]}},
			"recipientAccountId": "111111111111"
		}
	}`, id, id, instanceID)
}

func rec(messageID, body string) record {
	return record{MessageID: messageID, Body: body}
}

func hasFailure(resp batchResponse, messageID string) bool {
	for _, f := range resp.BatchItemFailures {
		if f.ItemIdentifier == messageID {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

func TestHandleBatchMixedSuccessAndFailure(t *testing.T) {
	lister := &blockingLister{release: make(chan struct{})}
	close(lister.release) // don't actually block
	tagger := newRecordingTagger()
	tagger.failIDs["i-bad"] = throttleErr{}

	cfg := testCfg(t, true)
	eng := newEngineFor(t, cfg, lister, tagger)

	req := batchRequest{Records: []record{
		rec("m-good", eventBody("evt-good", "i-good")),
		rec("m-bad", eventBody("evt-bad", "i-bad")),
		rec("m-malformed", "not json at all"),
		rec("m-unmapped", `{"id":"x","detail-type":"AWS API Call via CloudTrail","account":"999999999999","region":"us-east-1","detail":{"eventName":"RunInstances","awsRegion":"us-east-1","eventID":"evt-unmapped","recipientAccountId":"999999999999"}}`),
	}}

	resp, err := handleBatch(context.Background(), quietLogger(), eng, cfg, req)
	if err != nil {
		t.Fatalf("handleBatch returned error: %v", err)
	}

	// Only the throttled message is reported as a failure.
	if !hasFailure(resp, "m-bad") {
		t.Error("throttled message must be reported as batch item failure")
	}
	for _, id := range []string{"m-good", "m-malformed", "m-unmapped"} {
		if hasFailure(resp, id) {
			t.Errorf("%s must be consumed, not retried", id)
		}
	}
	if len(resp.BatchItemFailures) != 1 {
		t.Errorf("failures = %+v, want exactly 1", resp.BatchItemFailures)
	}
}

func TestHandleBatchEmpty(t *testing.T) {
	cfg := testCfg(t, false)
	eng := newEngineFor(t, cfg, &blockingLister{release: closedChan()}, newRecordingTagger())
	resp, err := handleBatch(context.Background(), quietLogger(), eng, cfg, batchRequest{})
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Errorf("resp=%+v err=%v", resp, err)
	}
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// TestHandleBatchBoundsConcurrency verifies at most MaxConcurrency messages
// are in flight at once.
func TestHandleBatchBoundsConcurrency(t *testing.T) {
	const messages = 20
	lister := &blockingLister{release: make(chan struct{})}
	tagger := newRecordingTagger()
	cfg := testCfg(t, false) // dry-run: no tagging calls, lister is the gate
	cfg.MaxConcurrency = 5
	eng := newEngineFor(t, cfg, lister, tagger)

	req := batchRequest{}
	for i := 0; i < messages; i++ {
		req.Records = append(req.Records, rec(fmt.Sprintf("m-%d", i), eventBody(fmt.Sprintf("evt-%d", i), fmt.Sprintf("i-%d", i))))
	}

	done := make(chan batchResponse, 1)
	go func() {
		resp, _ := handleBatch(context.Background(), quietLogger(), eng, cfg, req)
		done <- resp
	}()

	// Wait until the semaphore is saturated (MaxConcurrency messages in
	// flight), then release. If concurrency were unbounded, more than
	// MaxConcurrency would be in flight at this point.
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
reached:
	for {
		select {
		case <-deadline:
			break reached
		case <-ticker.C:
			if atomic.LoadInt32(&lister.calls) >= int32(cfg.MaxConcurrency) {
				break reached
			}
		}
	}
	close(lister.release)
	resp := <-done

	if max := atomic.LoadInt32(&lister.maxSeen); max > int32(cfg.MaxConcurrency) {
		t.Errorf("max in-flight = %d, want <= %d", max, cfg.MaxConcurrency)
	}
	if atomic.LoadInt32(&lister.maxSeen) == 0 {
		t.Error("no messages were ever in flight")
	}
	if atomic.LoadInt32(&lister.calls) != messages {
		t.Errorf("lister calls = %d, want %d", lister.calls, messages)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("unexpected failures: %+v", resp.BatchItemFailures)
	}
}

// TestHandleBatchRespectsCancellation verifies that cancelling the context
// mid-batch reports unprocessed messages as failures (so SQS redelivers them)
// and returns promptly.
func TestHandleBatchRespectsCancellation(t *testing.T) {
	lister := &blockingLister{release: make(chan struct{})}
	tagger := newRecordingTagger()
	cfg := testCfg(t, false)
	eng := newEngineFor(t, cfg, lister, tagger)

	req := batchRequest{}
	for i := 0; i < 10; i++ {
		req.Records = append(req.Records, rec(fmt.Sprintf("m-%d", i), eventBody(fmt.Sprintf("evt-%d", i), fmt.Sprintf("i-%d", i))))
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan batchResponse, 1)
	go func() {
		resp, _ := handleBatch(ctx, quietLogger(), eng, cfg, req)
		done <- resp
	}()

	// Let a couple of messages start, then cancel.
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt32(&lister.calls) < 2 {
		select {
		case <-deadline:
			t.Fatal("messages never started")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	close(lister.release) // unblock in-flight work so the handler can finish

	select {
	case resp := <-done:
		if len(resp.BatchItemFailures) == 0 {
			t.Error("cancelled batch must report failures for redelivery")
		}
		for _, f := range resp.BatchItemFailures {
			if f.ItemIdentifier == "" {
				t.Error("failure with empty item identifier")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handleBatch did not return after cancellation")
	}
}

func TestHandleBatchDuplicateMessages(t *testing.T) {
	lister := &blockingLister{release: closedChan()}
	tagger := newRecordingTagger()
	cfg := testCfg(t, true)
	eng := newEngineFor(t, cfg, lister, tagger)

	body := eventBody("evt-dup", "i-dup")
	req := batchRequest{Records: []record{
		rec("m-1", body),
		rec("m-2", body), // same event delivered twice in one batch
	}}

	resp, _ := handleBatch(context.Background(), quietLogger(), eng, cfg, req)
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("failures = %+v", resp.BatchItemFailures)
	}
	tagger.mu.Lock()
	calls := len(tagger.applied["i-dup"])
	tagger.mu.Unlock()
	if calls != 3 {
		// 3 policy tags applied exactly once; the duplicate is suppressed.
		t.Errorf("applied tags for i-dup = %d, want 3 (one application, duplicate suppressed)", calls)
	}
}

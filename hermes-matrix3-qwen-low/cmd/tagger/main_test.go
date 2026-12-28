package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"tagpipeline/internal/policy"
	"tagpipeline/internal/tagger"
)

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func validConfig(t *testing.T) {
	t.Helper()
	setEnv(t, map[string]string{
		"PIPELINE_ACCOUNT": "111122223333",
		"MANAGED_BY":       "tag-pipeline",
		"ACCOUNT_ENV_MAP":  "111122223333=prod,222233334444=dev",
		"ROLE_ALLOWLIST":   "222233334444=arn:aws:iam::222233334444:role/tag-pipeline",
		"DRY_RUN":          "true",
		"MAX_CONCURRENCY":  "5",
	})
}

func runInstanceBody(eventID string) string {
	return fmt.Sprintf(`{
	  "version":"0","id":"env-%s","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2",
	  "detail":{"eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-east-1",
	    "eventID":"%s",
	    "userIdentity":{"type":"AssumedRole","accountId":"111122223333",
	      "arn":"arn:aws:sts::111122223333:assumed-role/deployer/sess",
	      "sessionContext":{"sessionIssuer":{"arn":"arn:aws:iam::111122223333:role/deployer","sessionName":"sess"}}},
	    "responseElements":{"instancesSet":{"items":[{"instanceId":"i-%s"}]}}}}`,
		eventID, eventID, eventID)
}

// fakeTaggerFunc records which resources were tagged.
type fakeTaggerFunc struct {
	mu      sync.Mutex
	tagged  map[string]int
	failIDs map[string]error
	delay   time.Duration
}

func (f *fakeTaggerFunc) Kind() string { return "fake" }

func (f *fakeTaggerFunc) EnsureTags(ctx context.Context, account, region, id string, tags map[string]string, dryRun bool) error {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagged[id]++
	if err, ok := f.failIDs[id]; ok {
		return err
	}
	return nil
}

func installFake(t *testing.T, f *fakeTaggerFunc) {
	t.Helper()
	old := buildTagger
	buildTagger = func(cfg config) (*tagger.Tagger, error) {
		return tagger.New(tagger.Options{
			Policy: policyCfg(cfg),
			Handlers: map[string]tagger.ResourceTagger{
				"ec2:instance":   f,
				"ec2:volume":     f,
				"rds:dbinstance": f,
			},
			Resolver:       &tagger.AllowlistResolver{PipelineAccount: cfg.PipelineAccount, Roles: cfg.Roles},
			MaxConcurrency: cfg.MaxConcurrency,
			DryRun:         cfg.DryRun,
		})
	}
	t.Cleanup(func() { buildTagger = old })
}

func policyCfg(cfg config) policy.Config {
	return policy.Config{
		AccountEnvironment: cfg.AccountEnv,
		ManagedBy:          cfg.ManagedBy,
		DryRun:             cfg.DryRun,
	}
}

func sqsEvent(records ...events.SQSMessage) events.SQSEvent {
	return events.SQSEvent{Records: records}
}

func TestHandlerMixedBatchPartialFailure(t *testing.T) {
	validConfig(t)
	f := &fakeTaggerFunc{tagged: map[string]int{}, failIDs: map[string]error{"i-ev-bad": errors.New("boom")}}
	installFake(t, f)

	evt := sqsEvent(
		events.SQSMessage{MessageId: "m1", Body: runInstanceBody("ev-good")},
		events.SQSMessage{MessageId: "m2", Body: runInstanceBody("ev-bad")},
		events.SQSMessage{MessageId: "m3", Body: "garbage"},
	)
	resp, err := Handler(context.Background(), evt)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 2 {
		t.Fatalf("expected 2 batch item failures, got %d: %+v", len(resp.BatchItemFailures), resp.BatchItemFailures)
	}
	got := map[string]bool{}
	for _, bf := range resp.BatchItemFailures {
		got[bf.ItemIdentifier] = true
	}
	if !got["m2"] || !got["m3"] || got["m1"] {
		t.Fatalf("unexpected failures: %v", got)
	}
	if f.tagged["i-ev-good"] != 1 {
		t.Fatalf("good message not tagged: %v", f.tagged)
	}
}

func TestHandlerDuplicateEventSkipped(t *testing.T) {
	validConfig(t)
	processed = newEventCache(time.Minute, 100) // reset per-test
	f := &fakeTaggerFunc{tagged: map[string]int{}, failIDs: map[string]error{}}
	installFake(t, f)

	body := runInstanceBody("ev-dup")
	evt := sqsEvent(
		events.SQSMessage{MessageId: "m1", Body: body},
		events.SQSMessage{MessageId: "m2", Body: body}, // same EventID, different MessageID
	)
	resp, err := Handler(context.Background(), evt)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %+v", resp.BatchItemFailures)
	}
	if f.tagged["i-ev-dup"] != 1 {
		t.Fatalf("duplicate event tagged %d times, want 1", f.tagged["i-ev-dup"])
	}
}

func TestHandlerFailedMessageRemainsRedeliverable(t *testing.T) {
	validConfig(t)
	processed = newEventCache(time.Minute, 100)
	f := &fakeTaggerFunc{tagged: map[string]int{}, failIDs: map[string]error{"i-ev-flaky": errors.New("throttled")}}
	installFake(t, f)

	body := runInstanceBody("ev-flaky")
	evt := sqsEvent(events.SQSMessage{MessageId: "m1", Body: body})
	resp, _ := Handler(context.Background(), evt)
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("expected failure, got %+v", resp.BatchItemFailures)
	}
	// Redelivery with the SAME message id and event id must be processed again.
	f.failIDs["i-ev-flaky"] = nil
	resp2, _ := Handler(context.Background(), sqsEvent(events.SQSMessage{MessageId: "m1", Body: body}))
	if len(resp2.BatchItemFailures) != 0 {
		t.Fatalf("redelivery unexpectedly failed: %+v", resp2.BatchItemFailures)
	}
	if f.tagged["i-ev-flaky"] != 2 {
		t.Fatalf("redelivery not reprocessed: %v", f.tagged)
	}
}

func TestHandlerConcurrentDuplicateDelivery(t *testing.T) {
	validConfig(t)
	processed = newEventCache(time.Minute, 100)
	f := &fakeTaggerFunc{tagged: map[string]int{}, failIDs: map[string]error{}, delay: 10 * time.Millisecond}
	installFake(t, f)

	// Three concurrent invocations of the same event (EventBridge duplicate
	// delivery). Each invocation gets its own execution environment in real
	// life; here we exercise the in-batch + cache dedupe under -race.
	body := runInstanceBody("ev-conc")
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			Handler(context.Background(), sqsEvent(
				events.SQSMessage{MessageId: fmt.Sprintf("m-%d", i), Body: body},
				events.SQSMessage{MessageId: fmt.Sprintf("m-%d-dup", i), Body: body},
			))
		}(i)
	}
	wg.Wait()
	if f.tagged["i-ev-conc"] != 1 {
		t.Fatalf("concurrent duplicates tagged %d times, want 1", f.tagged["i-ev-conc"])
	}
}

func TestLoadConfigValidation(t *testing.T) {
	cases := []map[string]string{
		{"MANAGED_BY": ""},
		{"MANAGED_BY": "x", "MAX_CONCURRENCY": "9"},
		{"MANAGED_BY": "x", "MAX_CONCURRENCY": "0"},
		{"MANAGED_BY": "x", "DRY_RUN": "maybe"},
		{"MANAGED_BY": "x", "ACCOUNT_ENV_MAP": "badentry"},
		{"MANAGED_BY": "x", "ROLE_ALLOWLIST": "badentry"},
	}
	for i, env := range cases {
		os.Clearenv()
		for k, v := range env {
			t.Setenv(k, v)
		}
		if _, err := loadConfig(); err == nil {
			t.Errorf("case %d: expected error for %v", i, env)
		}
	}
	validConfig(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountEnv["111122223333"] != "prod" || !cfg.DryRun || cfg.MaxConcurrency != 5 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestEventCacheTTL(t *testing.T) {
	c := newEventCache(50*time.Millisecond, 10)
	if !c.reserve("e1") {
		t.Fatal("first reserve should succeed")
	}
	c.commit("e1")
	if !c.seenRecently("e1") {
		t.Fatal("should be seen")
	}
	if c.reserve("e1") {
		t.Fatal("committed id must not be reservable")
	}
	time.Sleep(80 * time.Millisecond)
	if c.seenRecently("e1") {
		t.Fatal("should have expired")
	}
	if !c.reserve("e1") {
		t.Fatal("expired id should be reservable again")
	}
	c.release("e1")
	if c.seenRecently("") {
		t.Fatal("empty id must not be deduped")
	}
}

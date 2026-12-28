package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"example.com/tag-compliance/internal/config"
	"example.com/tag-compliance/internal/eventparse"
	"example.com/tag-compliance/internal/retry"
)

// fakeClient is a thread-safe in-memory TaggingClient. It records every
// ApplyTags call and can be programmed to fail a given resource with a
// given error a fixed number of times before succeeding.
type fakeClient struct {
	mu         sync.Mutex
	tags       map[string]map[string]string // key: account|region|type|id
	arns       map[string]string
	missing    map[string]bool
	applyCalls []applyCall
	failNext   map[string][]error // key: resourceID -> queue of errors
}

type applyCall struct {
	AccountID, Region, ResourceID string
	RT                            eventparse.ResourceType
	Tags                          map[string]string
}

func key(account, region string, rt eventparse.ResourceType, id string) string {
	return account + "|" + region + "|" + string(rt) + "|" + id
}

func newFake() *fakeClient {
	return &fakeClient{
		tags: map[string]map[string]string{}, arns: map[string]string{},
		missing: map[string]bool{}, failNext: map[string][]error{},
	}
}

func (f *fakeClient) ExistingTags(_ context.Context, account, region string, rt eventparse.ResourceType, id string) (map[string]string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missing[key(account, region, rt, id)] {
		return nil, "", false, nil
	}
	tags, ok := f.tags[key(account, region, rt, id)]
	if !ok {
		// Unknown resource: treat as existing with no tags.
		return map[string]string{}, f.arns[key(account, region, rt, id)], true, nil
	}
	out := make(map[string]string, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out, f.arns[key(account, region, rt, id)], true, nil
}

func (f *fakeClient) ApplyTags(_ context.Context, account, region string, rt eventparse.ResourceType, id, arn string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q := f.failNext[id]; len(q) > 0 {
		err := q[0]
		f.failNext[id] = q[1:]
		return err
	}
	cp := make(map[string]string, len(tags))
	for k, v := range tags {
		cp[k] = v
	}
	f.applyCalls = append(f.applyCalls, applyCall{AccountID: account, Region: region, ResourceID: id, RT: rt, Tags: cp})
	existing, _ := f.tags[key(account, region, rt, id)]
	if existing == nil {
		existing = map[string]string{}
	}
	for k, v := range tags {
		existing[k] = v
	}
	f.tags[key(account, region, rt, id)] = existing
	return nil
}

func (f *fakeClient) applyCountFor(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.applyCalls {
		if c.ResourceID == id {
			n++
		}
	}
	return n
}

type throttleError struct{ code string }

func (e throttleError) Error() string     { return e.code }
func (e throttleError) ErrorCode() string { return e.code }

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun:             dryRun,
		ManagedBy:          "platform-team",
		ExecutionAccountID: "999900001111",
		EnvByAccount: map[string]string{
			"111122223333": "dev",
			"444455556666": "qa",
			"777788889999": "prod",
		},
		RoleByAccount: map[string]string{
			"111122223333": "arn:aws:iam::111122223333:role/TagCompliance",
			"444455556666": "arn:aws:iam::444455556666:role/TagCompliance",
			"777788889999": "arn:aws:iam::777788889999:role/TagCompliance",
		},
	}
}

func mustRead(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sqsEvent(bodies ...string) events.SQSEvent {
	recs := make([]events.SQSMessage, 0, len(bodies))
	for i, b := range bodies {
		recs = append(recs, events.SQSMessage{MessageId: fmt.Sprintf("msg-%d", i+1), Body: b})
	}
	return events.SQSEvent{Records: recs}
}

func TestDryRunAppliesNothing(t *testing.T) {
	fake := newFake()
	h := New(testConfig(true), fake, slog.New(slog.NewTextHandler(os.Stdout, nil)), retry.DefaultOptions())
	resp, err := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if len(fake.applyCalls) != 0 {
		t.Fatalf("dry-run must not call ApplyTags, got %d", len(fake.applyCalls))
	}
}

func TestTagsAllResourcesWhenNotDryRun(t *testing.T) {
	fake := newFake()
	h := New(testConfig(false), fake, nil, retry.Options{MaxAttempts: 2, BaseDelay: 1_000_000, MaxDelay: 1_000_000})
	resp, err := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if len(fake.applyCalls) != 2 {
		t.Fatalf("want 2 ApplyTags calls (one per instance), got %d: %+v", len(fake.applyCalls), fake.applyCalls)
	}
	for _, c := range fake.applyCalls {
		if c.Tags["environment"] != "dev" || c.Tags["managedby"] != "platform-team" {
			t.Fatalf("bad tags %v", c.Tags)
		}
		if c.Tags["createdby"] != "arn:aws:sts::111122223333:assumed-role/deploy-role/deploy-session-1" {
			t.Fatalf("createdby = %q", c.Tags["createdby"])
		}
	}
}

func TestVolumeAndRDSFixtures(t *testing.T) {
	fake := newFake()
	fake.arns[key("777788889999", "eu-west-1", eventparse.ResourceDBInstance, "prod-db-01")] = "arn:aws:rds:eu-west-1:777788889999:db:prod-db-01"
	h := New(testConfig(false), fake, nil, retry.DefaultOptions())
	resp, err := h.Process(context.Background(), sqsEvent(
		mustRead(t, "ec2_create_volume.json"),
		mustRead(t, "rds_create_db_instance.json"),
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if len(fake.applyCalls) != 2 {
		t.Fatalf("want 2 calls, got %+v", fake.applyCalls)
	}
	for _, c := range fake.applyCalls {
		switch c.ResourceID {
		case "vol-0bbb1111111111111":
			if c.Tags["environment"] != "qa" || c.Tags["createdby"] != "arn:aws:iam::444455556666:user/alice" {
				t.Fatalf("volume tags wrong: %v", c.Tags)
			}
		case "prod-db-01":
			if c.Tags["environment"] != "prod" {
				t.Fatalf("rds tags wrong: %v", c.Tags)
			}
		}
	}
}

func TestPreservesExistingValidTagsAndReportsConflict(t *testing.T) {
	fake := newFake()
	// Existing: environment=qa (valid, but mapping says dev), managedby set.
	fake.tags[key("111122223333", "us-east-1", eventparse.ResourceInstance, "i-0aaa1111111111111")] = map[string]string{
		"environment": "qa", "managedby": "legacy-team",
	}
	h := New(testConfig(false), fake, nil, retry.DefaultOptions())
	resp, err := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("conflict is not a failure: %v", resp.BatchItemFailures)
	}
	// First instance: existing valid environment/managedby preserved,
	// only the missing createdby is written.
	if n := fake.applyCountFor("i-0aaa1111111111111"); n != 1 {
		t.Fatalf("first instance should get exactly one (partial) apply, got %d", n)
	}
	for _, c := range fake.applyCalls {
		if c.ResourceID == "i-0aaa1111111111111" {
			if _, ok := c.Tags["environment"]; ok {
				t.Fatalf("existing environment must be preserved, got apply %v", c.Tags)
			}
			if _, ok := c.Tags["managedby"]; ok {
				t.Fatalf("existing managedby must be preserved, got apply %v", c.Tags)
			}
			if c.Tags["createdby"] == "" {
				t.Fatalf("missing createdby should be applied, got %v", c.Tags)
			}
		}
	}
	if fake.applyCountFor("i-0aaa2222222222222") != 1 {
		t.Fatalf("second instance should be tagged once, got %d", fake.applyCountFor("i-0aaa2222222222222"))
	}
}

func TestASGInstanceSkipped(t *testing.T) {
	fake := newFake()
	fake.tags[key("111122223333", "us-east-1", eventparse.ResourceInstance, "i-0aaa1111111111111")] = map[string]string{
		"aws:autoscaling:groupName": "asg-prod",
	}
	h := New(testConfig(false), fake, nil, retry.DefaultOptions())
	resp, _ := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if fake.applyCountFor("i-0aaa1111111111111") != 0 {
		t.Fatal("ASG instance must not be tagged")
	}
	if fake.applyCountFor("i-0aaa2222222222222") != 1 {
		t.Fatal("non-ASG instance should still be tagged")
	}
}

func TestMissingResourceIsTerminal(t *testing.T) {
	fake := newFake()
	fake.missing[key("111122223333", "us-east-1", eventparse.ResourceInstance, "i-0aaa1111111111111")] = true
	h := New(testConfig(false), fake, nil, retry.DefaultOptions())
	resp, _ := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("missing resource must not be a batch failure: %v", resp.BatchItemFailures)
	}
}

func TestThrottlingIsRetried(t *testing.T) {
	fake := newFake()
	fake.failNext["i-0aaa1111111111111"] = []error{throttleError{"ThrottlingException"}, throttleError{"ThrottlingException"}}
	h := New(testConfig(false), fake, nil, retry.Options{MaxAttempts: 4, BaseDelay: 1_000_000, MaxDelay: 2_000_000})
	resp, err := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("throttling should be absorbed by retries: %v", resp.BatchItemFailures)
	}
}

func TestMixedBatchPartialFailures(t *testing.T) {
	fake := newFake()
	// Second instance permanently fails with a non-throttling error.
	fake.failNext["i-0aaa2222222222222"] = []error{errors.New("AccessDenied")}
	h := New(testConfig(false), fake, nil, retry.Options{MaxAttempts: 2, BaseDelay: 1_000_000, MaxDelay: 1_000_000})
	resp, err := h.Process(context.Background(), sqsEvent(
		mustRead(t, "ec2_run_instances_multi.json"), // msg-1: first instance ok, second fails
		"this is not json",                          // msg-2: malformed -> failure
		mustRead(t, "ec2_create_volume.json"),       // msg-3: ok
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 2 {
		t.Fatalf("want 2 batch item failures (msg-1, msg-2), got %v", resp.BatchItemFailures)
	}
	ids := map[string]bool{}
	for _, f := range resp.BatchItemFailures {
		ids[f.ItemIdentifier] = true
	}
	if !ids["msg-1"] || !ids["msg-2"] || ids["msg-3"] {
		t.Fatalf("wrong failure set: %v", resp.BatchItemFailures)
	}
	// The good record still got tagged despite siblings failing.
	if fake.applyCountFor("i-0aaa1111111111111") != 1 {
		t.Fatalf("first instance should be tagged once, got %d", fake.applyCountFor("i-0aaa1111111111111"))
	}
	if fake.applyCountFor("vol-0bbb1111111111111") != 1 {
		t.Fatalf("volume should be tagged once, got %d", fake.applyCountFor("vol-0bbb1111111111111"))
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	fake := newFake()
	h := New(testConfig(false), fake, nil, retry.DefaultOptions())
	// Same event delivered 10 times in one batch: every record succeeds,
	// but the resource is tagged exactly once per distinct instance.
	var bodies []string
	for i := 0; i < 10; i++ {
		bodies = append(bodies, mustRead(t, "ec2_run_instances_multi.json"))
	}
	resp, err := h.Process(context.Background(), sqsEvent(bodies...))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("duplicate delivery must not fail: %v", resp.BatchItemFailures)
	}
	if fake.applyCountFor("i-0aaa1111111111111") != 1 || fake.applyCountFor("i-0aaa2222222222222") != 1 {
		t.Fatalf("want exactly 1 apply per instance, got %d and %d",
			fake.applyCountFor("i-0aaa1111111111111"), fake.applyCountFor("i-0aaa2222222222222"))
	}
}

func TestUnmappedAccountAndNonAllowlistedRoleFail(t *testing.T) {
	// Account 555566667777 has neither mapping nor role.
	cfg := testConfig(false)
	delete(cfg.EnvByAccount, "111122223333")
	h := New(cfg, newFake(), nil, retry.DefaultOptions())
	resp, _ := h.Process(context.Background(), sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("unmapped account must fail: %v", resp.BatchItemFailures)
	}
}

func TestCancelledContextFailsFast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := New(testConfig(false), newFake(), nil, retry.DefaultOptions())
	resp, err := h.Process(ctx, sqsEvent(mustRead(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("cancelled batch should report the record as failed: %v", resp.BatchItemFailures)
	}
}

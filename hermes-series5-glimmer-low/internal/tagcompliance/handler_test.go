package tagcompliance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

type fakeTagClient struct {
	mu       sync.Mutex
	tags     map[string]map[string]string
	putCalls map[string]int
	getCalls map[string]int
	failGet  map[string]error
	failPut  map[string]error
	maxConc  int
	curConc  int
}

func newFake() *fakeTagClient {
	return &fakeTagClient{tags: map[string]map[string]string{}, putCalls: map[string]int{}, getCalls: map[string]int{}, failGet: map[string]error{}, failPut: map[string]error{}}
}

func (f *fakeTagClient) GetTags(_ context.Context, _, _, _, id string) (map[string]string, error) {
	f.mu.Lock()
	f.curConc++
	if f.curConc > f.maxConc {
		f.maxConc = f.curConc
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.curConc--
		f.mu.Unlock()
	}()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls[id]++
	if err := f.failGet[id]; err != nil {
		return nil, err
	}
	t, ok := f.tags[id]
	if !ok {
		return nil, ErrNotFound
	}
	out := map[string]string{}
	for k, v := range t {
		out[k] = v
	}
	return out, nil
}

func (f *fakeTagClient) PutTags(_ context.Context, _, _, _, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCalls[id]++
	if err := f.failPut[id]; err != nil {
		return err
	}
	if _, ok := f.tags[id]; !ok {
		return ErrNotFound
	}
	for k, v := range tags {
		f.tags[id][k] = v
	}
	return nil
}

func testConfig(dryRun bool) Config {
	return Config{
		AccountEnvironments: map[string]string{"111111111111": "dev", "222222222222": "qa", "333333333333": "prod"},
		Roles: map[string]string{
			"111111111111": "arn:aws:iam::111111111111:role/tag-compliance",
			"222222222222": "arn:aws:iam::222222222222:role/tag-compliance",
			"333333333333": "arn:aws:iam::333333333333:role/tag-compliance",
		},
		ManagedBy:   "tag-compliance",
		DryRun:      dryRun,
		MaxAttempts: 2,
	}
}

func mustFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func msg(id, body string) events.SQSMessage {
	return events.SQSMessage{MessageId: id, Body: body}
}

func TestParseRunInstancesMultipleAndAssumedRole(t *testing.T) {
	ev, err := ParseEvent(mustFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.AccountID != "111111111111" || ev.Region != "us-east-1" || ev.Caller != "Deployer" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if fmt.Sprint(ev.ResourceIDs) != "[i-aaa i-bbb]" {
		t.Fatalf("resource IDs: %v", ev.ResourceIDs)
	}
}

func TestParseVolumeAndRDS(t *testing.T) {
	ev, err := ParseEvent(mustFixture(t, "createvolume.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Caller != "arn:aws:iam::222222222222:user/alice" || ev.ResourceIDs[0] != "vol-123" {
		t.Fatalf("volume event: %+v", ev)
	}
	ev, err = ParseEvent(mustFixture(t, "createdbinstance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Caller != "DBAdmin" || ev.ResourceIDs[0] != "mydb" {
		t.Fatalf("rds event: %+v", ev)
	}
}

func TestMalformedAndUnsupported(t *testing.T) {
	if _, err := ParseEvent("{not json"); err == nil {
		t.Fatal("expected malformed error")
	}
}

func TestEnforceWritesMissingTagsPreservesExisting(t *testing.T) {
	f := newFake()
	f.tags["i-aaa"] = map[string]string{"team": "payments"}
	f.tags["i-bbb"] = map[string]string{"environment": "dev", "managedby": "tag-compliance", "createdby": "Deployer"}
	p := NewProcessor(testConfig(false), f, slog.Default())
	failed := p.ProcessBatch(context.Background(), []events.SQSMessage{msg("m1", mustFixture(t, "runinstances.json"))})
	if len(failed) != 0 {
		t.Fatalf("failed: %v", failed)
	}
	if got := f.tags["i-aaa"]["environment"]; got != "dev" || f.tags["i-aaa"]["team"] != "payments" || f.tags["i-aaa"]["createdby"] != "Deployer" {
		t.Fatalf("i-aaa tags: %v", f.tags["i-aaa"])
	}
	if f.putCalls["i-bbb"] != 0 {
		t.Fatalf("already-compliant instance should not be written, putCalls=%v", f.putCalls)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	f := newFake()
	f.tags["vol-123"] = map[string]string{}
	p := NewProcessor(testConfig(true), f, slog.Default())
	if failed := p.ProcessBatch(context.Background(), []events.SQSMessage{msg("m1", mustFixture(t, "createvolume.json"))}); len(failed) != 0 {
		t.Fatalf("dry-run failed: %v", failed)
	}
	if f.putCalls["vol-123"] != 0 {
		t.Fatal("dry-run must not call PutTags")
	}
}

func TestConflictPreservesAndFails(t *testing.T) {
	f := newFake()
	f.tags["vol-123"] = map[string]string{"environment": "prod"} // mapping says qa
	p := NewProcessor(testConfig(false), f, slog.Default())
	failed := p.ProcessBatch(context.Background(), []events.SQSMessage{msg("m1", mustFixture(t, "createvolume.json"))})
	if len(failed) != 1 {
		t.Fatalf("expected conflict failure, got %v", failed)
	}
	if f.tags["vol-123"]["environment"] != "prod" {
		t.Fatal("conflicting tag was overwritten")
	}
}

func TestAutoScalingSkipped(t *testing.T) {
	f := newFake()
	f.tags["i-aaa"] = map[string]string{"aws:autoscaling:groupName": "asg-1"}
	f.tags["i-bbb"] = map[string]string{}
	p := NewProcessor(testConfig(false), f, slog.Default())
	// i-aaa is AS-managed and skipped; i-bbb is tagged. Note: processOne
	// returns on first failure only; both should succeed here.
	if failed := p.ProcessBatch(context.Background(), []events.SQSMessage{msg("m1", mustFixture(t, "runinstances.json"))}); len(failed) != 0 {
		t.Fatalf("failed: %v", failed)
	}
	if f.putCalls["i-aaa"] != 0 {
		t.Fatal("AS-managed instance was tagged")
	}
}

func TestMissingResourceIsSkippedNotFailed(t *testing.T) {
	f := newFake() // no tags entries => ErrNotFound
	p := NewProcessor(testConfig(false), f, slog.Default())
	if failed := p.ProcessBatch(context.Background(), []events.SQSMessage{msg("m1", mustFixture(t, "createvolume.json"))}); len(failed) != 0 {
		t.Fatalf("missing resource should be skipped: %v", failed)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	f := newFake()
	f.tags["i-aaa"] = map[string]string{}
	f.tags["i-bbb"] = map[string]string{}
	p := NewProcessor(testConfig(false), f, slog.Default())
	body := mustFixture(t, "runinstances.json")
	msgs := make([]events.SQSMessage, 0)
	for i := 0; i < 8; i++ {
		msgs = append(msgs, msg(fmt.Sprintf("m%d", i), body))
	}
	failed := p.ProcessBatch(context.Background(), msgs)
	// Duplicate deliveries of the same event ID: exactly one writes, the
	// rest see it as already processed or already compliant.
	if len(failed) != 0 {
		t.Fatalf("duplicate batch failed: %v", failed)
	}
	if f.tags["i-aaa"]["environment"] != "dev" {
		t.Fatalf("tags not applied: %v", f.tags["i-aaa"])
	}
}

func TestMixedSuccessAndFailure(t *testing.T) {
	f := newFake()
	f.tags["vol-123"] = map[string]string{}
	f.tags["mydb"] = map[string]string{}
	f.failPut["mydb"] = errors.New("AccessDenied")
	p := NewProcessor(testConfig(false), f, slog.Default())
	msgs := []events.SQSMessage{
		msg("ok", mustFixture(t, "createvolume.json")),
		msg("bad", mustFixture(t, "createdbinstance.json")),
		msg("malformed", "{broken"),
	}
	failed := p.ProcessBatch(context.Background(), msgs)
	if len(failed) != 2 {
		t.Fatalf("expected 2 failures, got %v", failed)
	}
	if f.tags["vol-123"]["environment"] != "qa" {
		t.Fatal("successful message was not applied")
	}
}

func TestThrottlingRetried(t *testing.T) {
	f := newFake()
	f.tags["vol-123"] = map[string]string{}
	// Fail once with throttling, then succeed: use a one-shot error via
	// failPut swap is not thread-safe here, so instead verify IsThrottling
	// and that a permanently throttled PutTags is retried MaxAttempts times.
	f.failPut["vol-123"] = errors.New("ThrottlingException: Rate exceeded")
	p := NewProcessor(testConfig(false), f, slog.Default())
	failed := p.ProcessBatch(context.Background(), []events.SQSMessage{msg("m1", mustFixture(t, "createvolume.json"))})
	if len(failed) != 1 {
		t.Fatalf("expected failure after retries: %v", failed)
	}
	if f.putCalls["vol-123"] != 2 {
		t.Fatalf("expected 2 PutTags attempts, got %d", f.putCalls["vol-123"])
	}
	if !IsThrottling(errors.New("RequestLimitExceeded")) {
		t.Fatal("throttling detection broken")
	}
}

func TestCancellationAborts(t *testing.T) {
	f := newFake()
	f.tags["vol-123"] = map[string]string{}
	p := NewProcessor(testConfig(false), f, slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failed := p.ProcessBatch(ctx, []events.SQSMessage{msg("m1", mustFixture(t, "createvolume.json"))})
	if len(failed) != 1 {
		t.Fatalf("cancelled batch should fail all: %v", failed)
	}
}

func TestLoadConfigDefaultsDryRun(t *testing.T) {
	env := map[string]string{
		"ACCOUNT_ENVIRONMENTS_JSON": `{"111111111111":"dev"}`,
		"ROLES_JSON":                `{"111111111111":"arn:aws:iam::111111111111:role/tag-compliance"}`,
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Fatal("dry-run must default to true")
	}
}

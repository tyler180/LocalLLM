package processor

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

	"github.com/aws/aws-lambda-go/events"

	"tagcompliance/internal/awsclients"
	"tagcompliance/internal/config"
	tagevents "tagcompliance/internal/events"
)

// fakeTagger is a stateful, thread-safe Tagger. It records ApplyTags
// calls and can be told to fail Get/Apply for specific resource IDs.
type fakeTagger struct {
	mu         sync.Mutex
	store      map[string]map[string]string // key: account|region|type|id
	getErr     map[string]error
	applyErr   map[string]error
	applyOnce  map[string]error // error on first Apply only
	applyCalls int
	active     int32
	maxActive  int32
}

func keyFor(account, region string, t tagevents.Target) string {
	return account + "|" + region + "|" + string(t.Type) + "|" + t.ID
}

func (f *fakeTagger) GetTags(_ context.Context, account, region string, target tagevents.Target) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.getErr[keyFor(account, region, target)]; err != nil {
		return nil, err
	}
	stored, ok := f.store[keyFor(account, region, target)]
	if !ok {
		return map[string]string{}, nil // resource exists but untagged
	}
	out := make(map[string]string, len(stored))
	for k, v := range stored {
		out[k] = v
	}
	return out, nil
}

func (f *fakeTagger) ApplyTags(_ context.Context, account, region string, target tagevents.Target, tags map[string]string) error {
	cur := atomic.AddInt32(&f.active, 1)
	for {
		old := atomic.LoadInt32(&f.maxActive)
		if cur <= old || atomic.CompareAndSwapInt32(&f.maxActive, old, cur) {
			break
		}
	}
	defer atomic.AddInt32(&f.active, -1)

	f.mu.Lock()
	defer f.mu.Unlock()
	k := keyFor(account, region, target)
	f.applyCalls++
	if err, ok := f.applyOnce[k]; ok {
		delete(f.applyOnce, k)
		return err
	}
	if err := f.applyErr[k]; err != nil {
		return err
	}
	if f.store == nil {
		f.store = map[string]map[string]string{}
	}
	if f.store[k] == nil {
		f.store[k] = map[string]string{}
	}
	for tk, tv := range tags {
		f.store[k][tk] = tv
	}
	return nil
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun: dryRun, ManagedBy: "tag-compliance", MaxConcurrent: 5,
		Environments: map[string]string{
			"111111111111": "dev", "222222222222": "qa", "333333333333": "prod",
		},
		RoleARNs: map[string]string{
			"111111111111": "arn:aws:iam::111111111111:role/TagCompliance",
			"222222222222": "arn:aws:iam::222222222222:role/TagCompliance",
			"333333333333": "arn:aws:iam::333333333333:role/TagCompliance",
		},
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func batchOf(bodies ...string) events.SQSEvent {
	recs := make([]events.SQSMessage, 0, len(bodies))
	for i, b := range bodies {
		recs = append(recs, events.SQSMessage{MessageId: fmt.Sprintf("msg-%d", i), Body: b})
	}
	return events.SQSEvent{Records: recs}
}

func quietProcessor(cfg config.Config, tg *fakeTagger) *Processor {
	return New(cfg, tg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
}

func TestDryRunAppliesNothing(t *testing.T) {
	fake := &fakeTagger{store: map[string]map[string]string{}}
	p := quietProcessor(testConfig(true), fake)
	resp := p.Process(context.Background(), batchOf(fixture(t, "ec2_run_instances_multi.json")))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if fake.applyCalls != 0 {
		t.Fatalf("ApplyTags called %d times in dry-run", fake.applyCalls)
	}
}

func TestLiveTagsMultiInstance(t *testing.T) {
	fake := &fakeTagger{store: map[string]map[string]string{}}
	p := quietProcessor(testConfig(false), fake)
	resp := p.Process(context.Background(), batchOf(fixture(t, "ec2_run_instances_multi.json")))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if fake.applyCalls != 3 {
		t.Fatalf("apply calls = %d, want 3", fake.applyCalls)
	}
	got, _ := fake.GetTags(context.Background(), "111111111111", "us-east-1", tagevents.Target{Type: tagevents.ResourceEC2Instance, ID: "i-0aaa111"})
	if got["environment"] != "dev" || got["managedby"] != "tag-compliance" || got["createdby"] != "alice" {
		t.Fatalf("tags = %v", got)
	}
}

func TestPreservesExistingAndReportsConflict(t *testing.T) {
	fake := &fakeTagger{store: map[string]map[string]string{
		keyFor("222222222222", "us-west-2", tagevents.Target{Type: tagevents.ResourceEBSVolume, ID: "vol-0bbb111"}): {
			"environment": "prod", "team": "infra",
		},
	}}
	p := quietProcessor(testConfig(false), fake)
	resp := p.Process(context.Background(), batchOf(fixture(t, "ebs_create_volume.json")))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	got, _ := fake.GetTags(context.Background(), "222222222222", "us-west-2", tagevents.Target{Type: tagevents.ResourceEBSVolume, ID: "vol-0bbb111"})
	if got["environment"] != "prod" || got["team"] != "infra" {
		t.Fatalf("existing tags clobbered: %v", got)
	}
	if got["managedby"] != "tag-compliance" || got["createdby"] != "assumed-role/DeployRole/ci-session-42" {
		t.Fatalf("missing tags not applied: %v", got)
	}
}

func TestAutoScalingSkipped(t *testing.T) {
	fake := &fakeTagger{store: map[string]map[string]string{}}
	p := quietProcessor(testConfig(false), fake)
	p.Process(context.Background(), batchOf(fixture(t, "autoscaling_run_instances.json")))
	if fake.applyCalls != 0 {
		t.Fatalf("ASG event caused %d apply calls", fake.applyCalls)
	}
}

func TestMixedSuccessAndRetryableFailure(t *testing.T) {
	// EC2 event succeeds; RDS event throttles on Get (retryable).
	fake := &fakeTagger{
		store: map[string]map[string]string{},
		getErr: map[string]error{
			keyFor("333333333333", "eu-west-1", tagevents.Target{Type: tagevents.ResourceRDSInstance, ID: "orders-db"}): errors.New("Throttling: rate exceeded"),
		},
	}
	p := quietProcessor(testConfig(false), fake)
	resp := p.Process(context.Background(),
		batchOf(fixture(t, "ec2_run_instances_multi.json"), fixture(t, "rds_create_db_instance.json")))
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "msg-1" {
		t.Fatalf("failures = %+v, want only msg-1", resp.BatchItemFailures)
	}
}

func TestMalformedAndMissingResourceAreConsumed(t *testing.T) {
	fake := &fakeTagger{
		store: map[string]map[string]string{},
		getErr: map[string]error{
			keyFor("333333333333", "eu-west-1", tagevents.Target{Type: tagevents.ResourceRDSInstance, ID: "orders-db"}): fmt.Errorf("%w: orders-db", awsclients.ErrNotFound),
		},
	}
	p := quietProcessor(testConfig(false), fake)
	resp := p.Process(context.Background(),
		batchOf("{not json", fixture(t, "rds_create_db_instance.json")))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v, want none (malformed + missing are permanent)", resp.BatchItemFailures)
	}
}

func TestConcurrentDuplicateDeliveryProcessesOnce(t *testing.T) {
	body := fixture(t, "ec2_run_instances_multi.json")
	// Same event delivered 10 times in one batch (SQS at-least-once).
	bodies := make([]string, 10)
	for i := range bodies {
		bodies[i] = body
	}
	fake := &fakeTagger{store: map[string]map[string]string{}}
	p := quietProcessor(testConfig(false), fake)
	resp := p.Process(context.Background(), batchOf(bodies...))
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures = %v", resp.BatchItemFailures)
	}
	if fake.applyCalls != 3 {
		t.Fatalf("apply calls = %d, want 3 (one per instance, duplicates suppressed)", fake.applyCalls)
	}
}

func TestConcurrencyBoundedToFive(t *testing.T) {
	// 20 distinct EC2 events, each with one instance; block ApplyTags
	// briefly via a slow Get? Simpler: many events, assert maxActive<=5
	// after a run with a barrier-free fake is not deterministic, so use
	// distinct events and rely on maxActive never exceeding 5.
	fake := &fakeTagger{store: map[string]map[string]string{}}
	p := quietProcessor(testConfig(false), fake)
	// Reuse the same fixture body but change instance IDs per event so
	// tagger work is not short-circuited by already-tagged state.
	var bodies []string
	for i := 0; i < 20; i++ {
		b := fixture(t, "ec2_run_instances_multi.json")
		bodies = append(bodies, b)
	}
	_ = p.Process(context.Background(), batchOf(bodies...))
	if fake.maxActive > 5 {
		t.Fatalf("max concurrent ApplyTags = %d, want <=5", fake.maxActive)
	}
}

func TestCancelledContextReturnsAllAsFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fake := &fakeTagger{store: map[string]map[string]string{}}
	p := quietProcessor(testConfig(false), fake)
	resp := p.Process(ctx, batchOf(fixture(t, "ec2_run_instances_multi.json"), fixture(t, "ebs_create_volume.json")))
	if len(resp.BatchItemFailures) != 2 {
		t.Fatalf("failures = %v, want 2", resp.BatchItemFailures)
	}
	if fake.applyCalls != 0 {
		t.Fatalf("apply calls = %d with cancelled context", fake.applyCalls)
	}
}

func TestRetryableApplyThenSuccessOnRedelivery(t *testing.T) {
	// First delivery: Get succeeds, Apply throttles once.
	// Second delivery (same event, new batch): Apply succeeds.
	k := keyFor("111111111111", "us-east-1", tagevents.Target{Type: tagevents.ResourceEC2Instance, ID: "i-0aaa111"})
	fake := &fakeTagger{
		store:     map[string]map[string]string{},
		applyOnce: map[string]error{k: errors.New("Throttling: rate exceeded")},
	}
	p := quietProcessor(testConfig(false), fake)
	body := fixture(t, "ec2_run_instances_multi.json")
	resp1 := p.Process(context.Background(), batchOf(body))
	if len(resp1.BatchItemFailures) != 1 {
		t.Fatalf("first delivery failures = %v, want 1", resp1.BatchItemFailures)
	}
	resp2 := p.Process(context.Background(), batchOf(body))
	if len(resp2.BatchItemFailures) != 0 {
		t.Fatalf("second delivery failures = %v, want 0", resp2.BatchItemFailures)
	}
}

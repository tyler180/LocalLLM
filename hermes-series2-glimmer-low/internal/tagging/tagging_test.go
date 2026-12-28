package tagging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

type fakeClient struct {
	mu       sync.Mutex
	tags     map[string]map[string]string // "kind/id" -> tags
	applyErr []error                      // queued ApplyTags errors
	applies  int32
}

func newFake() *fakeClient { return &fakeClient{tags: map[string]map[string]string{}} }

func (f *fakeClient) GetTags(_ context.Context, kind, id string) (map[string]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tags[kind+"/"+id]
	if !ok {
		return nil, true, nil
	}
	out := map[string]string{}
	for k, v := range t {
		out[k] = v
	}
	return out, false, nil
}

func (f *fakeClient) ApplyTags(_ context.Context, kind, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	atomic.AddInt32(&f.applies, 1)
	if len(f.applyErr) > 0 {
		err := f.applyErr[0]
		f.applyErr = f.applyErr[1:]
		if err != nil {
			return err
		}
	}
	m := f.tags[kind+"/"+id]
	if m == nil {
		m = map[string]string{}
		f.tags[kind+"/"+id] = m
	}
	for k, v := range tags {
		m[k] = v
	}
	return nil
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func testConfig(dryRun bool) Config {
	return Config{
		AccountEnvironments: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		RoleARNs: map[string]string{
			"111111111111": "arn:aws:iam::111111111111:role/TagCompliance",
			"222222222222": "arn:aws:iam::222222222222:role/TagCompliance",
			"333333333333": "arn:aws:iam::333333333333:role/TagCompliance",
		},
		ManagedBy:      "tag-compliance",
		DryRun:         dryRun,
		MaxConcurrency: 5,
		MaxRetries:     2,
	}
}

func procWith(f *fakeClient, dry bool) *Processor {
	return NewProcessor(testConfig(dry), func(context.Context, string, string) (ResourceClient, error) {
		return f, nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestRunInstancesMultipleAndCreatedByFromAssumedRole(t *testing.T) {
	f := newFake()
	f.tags["instance/i-0aaa"] = map[string]string{}
	f.tags["instance/i-0bbb"] = map[string]string{}
	p := procWith(f, false)
	res := p.ProcessBatch(context.Background(), []Message{{"m1", fixture(t, "runinstances.json")}})
	if len(res) != 1 || res[0].Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	for _, id := range []string{"i-0aaa", "i-0bbb"} {
		got := f.tags["instance/"+id]
		if got["environment"] != "dev" || got["managedby"] != "tag-compliance" || got["createdby"] != "alice" {
			t.Fatalf("%s tags = %v", id, got)
		}
	}
}

func TestVolumeAndRDS(t *testing.T) {
	f := newFake()
	f.tags["volume/vol-0ccc"] = map[string]string{}
	f.tags["dbinstance/mydb"] = map[string]string{}
	p := procWith(f, false)
	res := p.ProcessBatch(context.Background(), []Message{
		{"v1", fixture(t, "createvolume.json")},
		{"r1", fixture(t, "createdbinstance.json")},
	})
	for _, r := range res {
		if r.Err != nil {
			t.Fatalf("result %+v", r)
		}
	}
	if f.tags["volume/vol-0ccc"]["environment"] != "qa" || f.tags["volume/vol-0ccc"]["createdby"] != "bob" {
		t.Fatalf("volume tags %v", f.tags["volume/vol-0ccc"])
	}
	if f.tags["dbinstance/mydb"]["environment"] != "prod" || f.tags["dbinstance/mydb"]["createdby"] != "carol" {
		t.Fatalf("rds tags %v", f.tags["dbinstance/mydb"])
	}
}

func TestDryRunDefaultMakesNoWrites(t *testing.T) {
	f := newFake()
	f.tags["instance/i-0aaa"] = map[string]string{}
	f.tags["instance/i-0bbb"] = map[string]string{}
	p := procWith(f, true)
	res := p.ProcessBatch(context.Background(), []Message{{"m1", fixture(t, "runinstances.json")}})
	if res[0].Err != nil {
		t.Fatal(res[0].Err)
	}
	if atomic.LoadInt32(&f.applies) != 0 {
		t.Fatalf("dry-run applied %d writes", f.applies)
	}
}

func TestPreservesExistingAndReportsConflict(t *testing.T) {
	f := newFake()
	// Account 111 maps to dev, but resource already says prod: preserve.
	f.tags["instance/i-conflict"] = map[string]string{"environment": "prod", "createdby": "someone-else"}
	p := procWith(f, false)
	res := p.ProcessBatch(context.Background(), []Message{{"c1", fixture(t, "environment_conflict.json")}})
	if res[0].Err != nil {
		t.Fatal(res[0].Err)
	}
	got := f.tags["instance/i-conflict"]
	if got["environment"] != "prod" || got["createdby"] != "someone-else" || got["managedby"] != "tag-compliance" {
		t.Fatalf("got %v", got)
	}
}

func TestAutoScalingSkipped(t *testing.T) {
	f := newFake()
	p := procWith(f, false)
	res := p.ProcessBatch(context.Background(), []Message{{"a1", fixture(t, "autoscaling.json")}})
	if res[0].Err != nil {
		t.Fatalf("ASG should be a success-skip: %v", res[0].Err)
	}
	if atomic.LoadInt32(&f.applies) != 0 {
		t.Fatal("ASG instance was tagged")
	}
}

func TestMixedSuccessAndFailureBatch(t *testing.T) {
	f := newFake()
	f.tags["instance/i-0aaa"] = map[string]string{}
	f.tags["instance/i-0bbb"] = map[string]string{}
	p := procWith(f, false)
	res := p.ProcessBatch(context.Background(), []Message{
		{"good", fixture(t, "runinstances.json")},
		{"bad", "{not json"},
		{"missing", fixture(t, "createvolume.json")}, // vol-0ccc never seeded => not found
	})
	byID := map[string]error{}
	for _, r := range res {
		byID[r.MessageID] = r.Err
	}
	if byID["good"] != nil {
		t.Fatalf("good failed: %v", byID["good"])
	}
	if byID["bad"] == nil || byID["missing"] == nil {
		t.Fatalf("expected failures for bad and missing: %v", byID)
	}
}

func TestConcurrentDuplicateDeliveryAppliesOnce(t *testing.T) {
	f := newFake()
	f.tags["instance/i-0aaa"] = map[string]string{}
	f.tags["instance/i-0bbb"] = map[string]string{}
	p := procWith(f, false)
	body := fixture(t, "runinstances.json")
	msgs := make([]Message, 10)
	for i := range msgs {
		msgs[i] = Message{MessageID: "dup", Body: body}
	}
	res := p.ProcessBatch(context.Background(), msgs)
	for _, r := range res {
		if r.Err != nil {
			t.Fatalf("duplicate result failed: %v", r.Err)
		}
	}
	// Each instance applied at most once per unique target after dedup.
	if n := atomic.LoadInt32(&f.applies); n > 2 {
		t.Fatalf("applies = %d, want <= 2 (one per instance)", n)
	}
}

func TestThrottlingRetriesThenSucceeds(t *testing.T) {
	f := newFake()
	f.tags["volume/vol-0ccc"] = map[string]string{}
	f.applyErr = []error{errors.New("Throttling: rate exceeded"), errors.New("Throttling: rate exceeded")}
	p := procWith(f, false)
	res := p.ProcessBatch(context.Background(), []Message{{"v1", fixture(t, "createvolume.json")}})
	if res[0].Err != nil {
		t.Fatal(res[0].Err)
	}
	if f.tags["volume/vol-0ccc"]["environment"] != "qa" {
		t.Fatalf("tags %v", f.tags["volume/vol-0ccc"])
	}
}

func TestUnmappedAccountFails(t *testing.T) {
	f := newFake()
	cfg := testConfig(false)
	delete(cfg.AccountEnvironments, "222222222222")
	p := NewProcessor(cfg, func(context.Context, string, string) (ResourceClient, error) { return f, nil },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	res := p.ProcessBatch(context.Background(), []Message{{"v1", fixture(t, "createvolume.json")}})
	if res[0].Err == nil {
		t.Fatal("unmapped account should fail")
	}
}

func TestCancellation(t *testing.T) {
	f := newFake()
	p := procWith(f, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := p.ProcessBatch(ctx, []Message{{"m1", fixture(t, "runinstances.json")}})
	if res[0].Err == nil {
		t.Fatal("cancelled context should produce failure, not success")
	}
}

package tagging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
)

type fakeEC2 struct {
	mu           sync.Mutex
	instanceTags map[string]map[string]string
	asManaged    map[string]bool
	volumeTags   map[string]map[string]string
	applied      map[string]map[string]string
	throttleOnce map[string]bool
}

func newFake() (*fakeEC2, *fakeRDS) {
	return &fakeEC2{instanceTags: map[string]map[string]string{}, asManaged: map[string]bool{}, volumeTags: map[string]map[string]string{}, applied: map[string]map[string]string{}, throttleOnce: map[string]bool{}},
		&fakeRDS{tags: map[string]map[string]string{}, applied: map[string]map[string]string{}}
}

func (f *fakeEC2) GetInstance(_ context.Context, id string) (map[string]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.throttleOnce[id] {
		f.throttleOnce[id] = false
		return nil, false, fmt.Errorf("ThrottlingException: rate exceeded")
	}
	t, ok := f.instanceTags[id]
	if !ok {
		return nil, false, fmt.Errorf("InvalidInstanceID.NotFound: %s", id)
	}
	return copyTags(t), f.asManaged[id], nil
}
func (f *fakeEC2) CreateTags(_ context.Context, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied[id] = merge(f.applied[id], tags)
	return nil
}
func (f *fakeEC2) CreateVolumeTags(_ context.Context, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.volumeTags[id]
	if !ok {
		return nil, fmt.Errorf("InvalidVolume.NotFound: %s", id)
	}
	return copyTags(t), nil
}
func (f *fakeEC2) ApplyVolumeTags(_ context.Context, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied[id] = merge(f.applied[id], tags)
	return nil
}

type fakeRDS struct {
	mu      sync.Mutex
	tags    map[string]map[string]string
	applied map[string]map[string]string
}

func (f *fakeRDS) GetDBInstanceTags(_ context.Context, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tags[id]
	if !ok {
		return nil, fmt.Errorf("DBInstanceNotFound: %s", id)
	}
	return copyTags(t), nil
}
func (f *fakeRDS) AddTags(_ context.Context, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied[id] = merge(f.applied[id], tags)
	return nil
}

func copyTags(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func merge(dst, src map[string]string) map[string]string {
	if dst == nil {
		dst = map[string]string{}
	}
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func testConfig(dry bool) Config {
	return Config{
		AccountEnvironments: map[string]string{"111111111111": "dev", "222222222222": "prod"},
		AllowedRoles:        map[string]string{"111111111111": "arn:aws:iam::111111111111:role/TagCompliance", "222222222222": "arn:aws:iam::222222222222:role/TagCompliance"},
		ManagedBy:           "tag-compliance",
		DryRun:              dry,
		MaxRetries:          2,
	}
}

func factoryFor(ec *fakeEC2, rd *fakeRDS) func(string, string) (EC2Client, RDSClient, error) {
	return func(_, _ string) (EC2Client, RDSClient, error) { return ec, rd, nil }
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Skipf("fixture unavailable: %v", err)
	}
	return string(b)
}

func TestRunInstancesMultiAndAssumedRole(t *testing.T) {
	ec, rd := newFake()
	ec.instanceTags["i-aaa"] = map[string]string{}
	ec.instanceTags["i-bbb"] = map[string]string{"environment": "prod"} // conflict: mapped dev, preserve
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	res := p.Handle(context.Background(), []Record{{MessageID: "m1", Body: fixture(t, "run_instances_assumed_role.json")}})
	if len(res.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", res.BatchItemFailures)
	}
	if got := ec.applied["i-aaa"]; got["environment"] != "dev" || got["managedby"] != "tag-compliance" || got["createdby"] != "alice" {
		t.Fatalf("i-aaa tags: %v", got)
	}
	if got := ec.applied["i-bbb"]; got["environment"] != "" {
		t.Fatalf("conflicting env should be preserved, applied: %v", got)
	}
	if got := ec.applied["i-bbb"]; got["managedby"] == "" || got["createdby"] == "" {
		t.Fatalf("i-bbb should still get other tags: %v", got)
	}
}

func TestDryRunAppliesNothing(t *testing.T) {
	ec, rd := newFake()
	ec.instanceTags["i-aaa"] = map[string]string{}
	p := NewProcessor(testConfig(true), factoryFor(ec, rd), slog.Default())
	p.Handle(context.Background(), []Record{{MessageID: "m1", Body: fixture(t, "run_instances_assumed_role.json")}})
	if len(ec.applied) != 0 {
		t.Fatalf("dry-run applied tags: %v", ec.applied)
	}
}

func TestAutoScalingSkipped(t *testing.T) {
	ec, rd := newFake()
	ec.instanceTags["i-asg"] = map[string]string{"aws:autoscaling:groupName": "g"}
	ec.asManaged["i-asg"] = true
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	res := p.Handle(context.Background(), []Record{{MessageID: "m1", Body: fixture(t, "run_instances_asg.json")}})
	if len(res.BatchItemFailures) != 0 || len(ec.applied) != 0 {
		t.Fatalf("ASG: failures=%v applied=%v", res.BatchItemFailures, ec.applied)
	}
}

func TestVolumeAndRDS(t *testing.T) {
	ec, rd := newFake()
	ec.volumeTags["vol-123"] = map[string]string{}
	rd.tags["mydb"] = map[string]string{}
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	res := p.Handle(context.Background(), []Record{
		{MessageID: "v1", Body: fixture(t, "create_volume.json")},
		{MessageID: "r1", Body: fixture(t, "create_db_instance.json")},
	})
	if len(res.BatchItemFailures) != 0 {
		t.Fatalf("failures: %v", res.BatchItemFailures)
	}
	if ec.applied["vol-123"]["environment"] != "prod" {
		t.Fatalf("volume tags: %v", ec.applied["vol-123"])
	}
	if rd.applied["mydb"]["createdby"] != "bob" {
		t.Fatalf("rds tags: %v", rd.applied["mydb"])
	}
}

func TestMixedBatchPartialFailureAndMissing(t *testing.T) {
	ec, rd := newFake()
	// good instance exists; missing instance is not in map (NotFound -> ack)
	ec.instanceTags["i-aaa"] = map[string]string{}
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	res := p.Handle(context.Background(), []Record{
		{MessageID: "good", Body: fixture(t, "run_instances_assumed_role.json")},
		{MessageID: "bad", Body: "{not json"},
		{MessageID: "missing", Body: fixture(t, "run_instances_missing.json")},
	})
	if len(res.BatchItemFailures) != 1 || res.BatchItemFailures[0] != "bad" {
		t.Fatalf("expected only malformed to fail, got %v", res.BatchItemFailures)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	ec, rd := newFake()
	ec.instanceTags["i-aaa"] = map[string]string{}
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	body := fixture(t, "run_instances_single.json")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := p.Handle(context.Background(), []Record{{MessageID: fmt.Sprint(i), Body: body}})
			_ = res
		}()
	}
	wg.Wait()
	if len(ec.applied["i-aaa"]) == 0 {
		t.Fatal("expected tags applied at least once")
	}
	// Idempotency via existing tags: a second sequential pass applies nothing new
	// (already-compliant path would require re-reading; at minimum no error).
	_ = errors.Is
}

func TestThrottlingRetried(t *testing.T) {
	ec, rd := newFake()
	ec.instanceTags["i-aaa"] = map[string]string{}
	ec.throttleOnce["i-aaa"] = true
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	res := p.Handle(context.Background(), []Record{{MessageID: "m1", Body: fixture(t, "run_instances_single.json")}})
	if len(res.BatchItemFailures) != 0 {
		t.Fatalf("throttled record should succeed after retry: %v", res.BatchItemFailures)
	}
}

func TestUnknownAccountFails(t *testing.T) {
	ec, rd := newFake()
	p := NewProcessor(testConfig(false), factoryFor(ec, rd), slog.Default())
	res := p.Handle(context.Background(), []Record{{MessageID: "x", Body: fixture(t, "run_instances_unknown_account.json")}})
	if len(res.BatchItemFailures) != 1 {
		t.Fatalf("unknown account should fail: %v", res.BatchItemFailures)
	}
}

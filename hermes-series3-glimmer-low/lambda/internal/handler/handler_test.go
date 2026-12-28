package handler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"tagcompliance/internal/config"
)

type fakeClient struct {
	mu        sync.Mutex
	tags      map[string]map[string]string
	applied   []string
	getErrs   map[string][]error
	applyErrs map[string][]error
}

func newFake() *fakeClient {
	return &fakeClient{tags: map[string]map[string]string{}, getErrs: map[string][]error{}, applyErrs: map[string][]error{}}
}

func (f *fakeClient) GetTags(_ context.Context, rt, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q := f.getErrs[id]; len(q) > 0 {
		f.getErrs[id] = q[1:]
		return nil, q[0]
	}
	out := map[string]string{}
	for k, v := range f.tags[id] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeClient) ApplyTags(_ context.Context, rt, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q := f.applyErrs[id]; len(q) > 0 {
		f.applyErrs[id] = q[1:]
		return q[0]
	}
	if f.tags[id] == nil {
		f.tags[id] = map[string]string{}
	}
	for k, v := range tags {
		f.tags[id][k] = v
	}
	f.applied = append(f.applied, id)
	return nil
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	// Tests run in lambda/internal/handler; fixtures are at repo root.
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun: dryRun, ManagedBy: "tag-compliance",
		AccountEnv:       map[string]string{"111111111111": "prod", "222222222222": "qa", "333333333333": "dev"},
		CrossAccountRole: map[string]string{"111111111111": "arn:aws:iam::111111111111:role/TagCompliance", "222222222222": "arn:aws:iam::222222222222:role/TagCompliance", "333333333333": "arn:aws:iam::333333333333:role/TagCompliance"},
		MaxAttempts:      3,
	}
}

func TestMixedSuccessAndFailure(t *testing.T) {
	fc := newFake()
	h := &Handler{Cfg: testConfig(false), MaxAttempts: 3, Backoff: time.Millisecond, Sleep: func(time.Duration) {},
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc, nil }}
	resp, err := h.Handle(context.Background(), SQSEvent{Records: []SQSRecord{
		{MessageID: "m1", Body: readFixture(t, "run_instances.json")},
		{MessageID: "m2", Body: readFixture(t, "create_volume.json")},
		{MessageID: "m3", Body: `{"detail":`},
		{MessageID: "m4", Body: readFixture(t, "create_db_instance.json")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "m3" {
		t.Fatalf("want only m3 failed, got %+v", resp.BatchItemFailures)
	}
	if got := fc.tags["i-0aaa111"]["environment"]; got != "prod" {
		t.Fatalf("instance env = %q", got)
	}
	if got := fc.tags["i-0aaa111"]["createdby"]; got != "DeployRole" {
		t.Fatalf("createdby = %q, want DeployRole (assumed role)", got)
	}
	if got := fc.tags["vol-0bbb111"]["createdby"]; got != "alice" {
		t.Fatalf("volume createdby = %q", got)
	}
	if got := fc.tags["mydb"]["environment"]; got != "dev" {
		t.Fatalf("rds env = %q", got)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	fc := newFake()
	h := &Handler{Cfg: testConfig(false), MaxAttempts: 3, Backoff: time.Millisecond, Sleep: func(time.Duration) {},
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc, nil }}
	body := readFixture(t, "run_instances.json")
	// 10 duplicate deliveries; with in-batch dedup only one batch should
	// successfully tag, but duplicates are not failures.
	var recs []SQSRecord
	for i := 0; i < 10; i++ {
		recs = append(recs, SQSRecord{MessageID: string(rune('a' + i)), Body: body})
	}
	resp, err := h.Handle(context.Background(), SQSEvent{Records: recs})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("duplicates should not fail: %+v", resp.BatchItemFailures)
	}
	if len(fc.applied) == 0 || len(fc.applied) > 2 {
		t.Fatalf("applied count %d want 1-2 (two instances, deduped)", len(fc.applied))
	}
}

func TestPreserveExistingAndSkipASGAndDryRun(t *testing.T) {
	fc := newFake()
	fc.tags["vol-0bbb111"] = map[string]string{"environment": "prod", "managedby": "other", "custom": "keep"}
	h := &Handler{Cfg: testConfig(true), MaxAttempts: 1,
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc, nil }}
	resp, _ := h.Handle(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "create_volume.json")}}})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("dry-run should succeed: %+v", resp)
	}
	if len(fc.applied) != 0 {
		t.Fatal("dry-run must not apply tags")
	}

	fc2 := newFake()
	fc2.tags["i-0aaa111"] = map[string]string{"aws:autoscaling:group/name": "asg-1"}
	fc2.tags["i-0aaa222"] = map[string]string{}
	h2 := &Handler{Cfg: testConfig(false), MaxAttempts: 1,
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc2, nil }}
	h2.Handle(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "run_instances.json")}}})
	if _, ok := fc2.tags["i-0aaa111"]["environment"]; ok {
		t.Fatal("ASG instance must be skipped")
	}
	if fc2.tags["i-0aaa222"]["environment"] != "prod" {
		t.Fatal("non-ASG instance should be tagged")
	}
}

func TestThrottlingRetry(t *testing.T) {
	fc := newFake()
	fc.getErrs["vol-0bbb111"] = []error{errors.New("RequestLimitExceeded: throttling")}
	h := &Handler{Cfg: testConfig(false), MaxAttempts: 3, Backoff: time.Millisecond, Sleep: func(time.Duration) {},
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc, nil }}
	resp, err := h.Handle(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "create_volume.json")}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("throttled get should retry and succeed: %+v", resp)
	}
}

func TestMissingResourceFailsRecord(t *testing.T) {
	fc := newFake()
	fc.getErrs["vol-0bbb111"] = []error{errors.New("ResourceNotFound: volume missing")}
	h := &Handler{Cfg: testConfig(false), MaxAttempts: 3, Backoff: time.Millisecond, Sleep: func(time.Duration) {},
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc, nil }}
	resp, _ := h.Handle(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "create_volume.json")}}})
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("missing resource should fail record: %+v", resp)
	}
}

func TestCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fc := newFake()
	h := &Handler{Cfg: testConfig(false), MaxAttempts: 1,
		Factory: func(context.Context, string, string) (ResourceClient, error) { return fc, nil }}
	resp, _ := h.Handle(ctx, SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "create_volume.json")}}})
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("cancelled context should fail record: %+v", resp)
	}
}

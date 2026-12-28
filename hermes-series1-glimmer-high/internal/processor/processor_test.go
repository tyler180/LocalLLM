package processor

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance/internal/client"
	"github.com/example/tag-compliance/internal/config"
)

// fakeClient records tag writes and serves canned existing tags.
type fakeClient struct {
	mu sync.Mutex

	instanceTags map[string]map[string]string
	instanceASG  map[string]bool
	volumeTags   map[string]map[string]string
	dbTags       map[string]map[string]string
	dbARN        map[string]string

	instanceErr map[string]error
	volumeErr   map[string]error
	dbErr       map[string]error

	// recorded writes
	instanceWrites []fakeWrite
	volumeWrites   []fakeWrite
	dbWrites       []fakeWrite
}

type fakeWrite struct {
	ID   string
	Tags map[string]string
}

func newFake() *fakeClient {
	return &fakeClient{
		instanceTags: map[string]map[string]string{},
		instanceASG:  map[string]bool{},
		volumeTags:   map[string]map[string]string{},
		dbTags:       map[string]map[string]string{},
		dbARN:        map[string]string{},
		instanceErr:  map[string]error{},
		volumeErr:    map[string]error{},
		dbErr:        map[string]error{},
	}
}

var _ client.ResourceClient = (*fakeClient)(nil)

func (f *fakeClient) GetInstanceTags(_ context.Context, id string) (map[string]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.instanceErr[id]; err != nil {
		return nil, false, err
	}
	tags, ok := f.instanceTags[id]
	if !ok {
		return nil, false, errors.New("InvalidInstanceID.NotFound: instance not found")
	}
	return copyMap(tags), f.instanceASG[id], nil
}

func (f *fakeClient) TagInstances(_ context.Context, ids []string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		f.instanceWrites = append(f.instanceWrites, fakeWrite{ID: id, Tags: copyMap(tags)})
		if f.instanceTags[id] == nil {
			f.instanceTags[id] = map[string]string{}
		}
		for k, v := range tags {
			f.instanceTags[id][k] = v
		}
	}
	return nil
}

func (f *fakeClient) GetVolumeTags(_ context.Context, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.volumeErr[id]; err != nil {
		return nil, err
	}
	tags, ok := f.volumeTags[id]
	if !ok {
		return nil, errors.New("InvalidVolume.NotFound: volume not found")
	}
	return copyMap(tags), nil
}

func (f *fakeClient) TagVolume(_ context.Context, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumeWrites = append(f.volumeWrites, fakeWrite{ID: id, Tags: copyMap(tags)})
	if f.volumeTags[id] == nil {
		f.volumeTags[id] = map[string]string{}
	}
	for k, v := range tags {
		f.volumeTags[id][k] = v
	}
	return nil
}

func (f *fakeClient) GetDBInstanceTags(_ context.Context, id string) (map[string]string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.dbErr[id]; err != nil {
		return nil, "", err
	}
	tags, ok := f.dbTags[id]
	if !ok {
		return nil, "", errors.New("DBInstanceNotFound: db instance not found")
	}
	return copyMap(tags), f.dbARN[id], nil
}

func (f *fakeClient) TagDBInstance(_ context.Context, id, _ string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dbWrites = append(f.dbWrites, fakeWrite{ID: id, Tags: copyMap(tags)})
	return nil
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func testConfig(dryRun bool) *config.Config {
	return &config.Config{
		DryRun:         dryRun,
		ManagedBy:      "tag-compliance",
		AccountEnv:     map[string]string{"111122223333": "dev", "444455556666": "qa", "777788889999": "prod"},
		Allowed:        map[string]bool{"111122223333": true, "444455556666": true, "777788889999": true},
		LocalAccount:   "111122223333",
		RoleName:       "TagComplianceRole",
		RoleTemplate:   "arn:aws:iam:{account}:role/{role}",
		MaxConcurrency: 5,
	}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func batch(records ...events.SQSMessage) events.SQSEvent {
	return events.SQSEvent{Records: records}
}

func TestProcessRunInstancesMulti(t *testing.T) {
	fake := newFake()
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{}
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))

	resp, err := p.Process(context.Background(), batch(events.SQSMessage{
		MessageId: "m1", Body: readFixture(t, "runinstances-multi.json"),
	}))
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %+v", resp.BatchItemFailures)
	}
	if len(fake.instanceWrites) != 2 {
		t.Fatalf("writes = %v", fake.instanceWrites)
	}
	for _, w := range fake.instanceWrites {
		if w.Tags["environment"] != "dev" || w.Tags["createdby"] != "alice" || w.Tags["managedby"] != "tag-compliance" {
			t.Fatalf("write tags = %v", w.Tags)
		}
	}
}

func TestProcessDryRunWritesNothing(t *testing.T) {
	fake := newFake()
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{}
	p := New(testConfig(true), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, err := p.Process(context.Background(), batch(events.SQSMessage{
		MessageId: "m1", Body: readFixture(t, "runinstances-multi.json"),
	}))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("dry-run resp=%+v err=%v", resp, err)
	}
	if len(fake.instanceWrites) != 0 {
		t.Fatalf("dry-run wrote tags: %v", fake.instanceWrites)
	}
}

func TestProcessASGSkipped(t *testing.T) {
	fake := newFake()
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{"aws:autoscaling:groupName": "web-asg"}
	fake.instanceASG["i-0aaaa111bbbb2222c"] = true
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, err := p.Process(context.Background(), batch(events.SQSMessage{
		MessageId: "m1", Body: readFixture(t, "runinstances-asg.json"),
	}))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("ASG resp=%+v err=%v", resp, err)
	}
	if len(fake.instanceWrites) != 0 {
		t.Fatalf("ASG instance was tagged: %v", fake.instanceWrites)
	}
}

func TestProcessVolumeAndDBInstance(t *testing.T) {
	fake := newFake()
	fake.volumeTags["vol-0aaaa111bbbb2222c"] = map[string]string{}
	fake.dbTags["orders-db"] = map[string]string{}
	fake.dbARN["orders-db"] = "arn:aws:rds:us-west-2:777788889999:db:orders-db"
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, err := p.Process(context.Background(), batch(
		events.SQSMessage{MessageId: "mv", Body: readFixture(t, "createvolume.json")},
		events.SQSMessage{MessageId: "md", Body: readFixture(t, "createdbinstance.json")},
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if len(fake.volumeWrites) != 1 || fake.volumeWrites[0].Tags["environment"] != "qa" || fake.volumeWrites[0].Tags["createdby"] != "bob" {
		t.Fatalf("volume writes = %v", fake.volumeWrites)
	}
	if len(fake.dbWrites) != 1 || fake.dbWrites[0].Tags["environment"] != "prod" || fake.dbWrites[0].Tags["createdby"] != "carol" {
		t.Fatalf("db writes = %v", fake.dbWrites)
	}
}

func TestProcessMixedSuccessAndFailure(t *testing.T) {
	fake := newFake()
	// Good instance.
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{}
	// Missing instance fixture uses i-0missing0000000000, not present -> error.
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, err := p.Process(context.Background(), batch(
		events.SQSMessage{MessageId: "good", Body: readFixture(t, "runinstances-multi.json")},
		events.SQSMessage{MessageId: "bad", Body: readFixture(t, "runinstances-missing.json")},
		events.SQSMessage{MessageId: "malformed", Body: "{not json"},
		events.SQSMessage{MessageId: "unsupported", Body: readFixture(t, "unsupported.json")},
	))
	if err != nil {
		t.Fatalf("Process returned batch error: %v", err)
	}
	got := map[string]bool{}
	for _, f := range resp.BatchItemFailures {
		got[f.ItemIdentifier] = true
	}
	if !got["bad"] || !got["malformed"] {
		t.Fatalf("expected bad+malformed failures, got %v", resp.BatchItemFailures)
	}
	if got["good"] || got["unsupported"] {
		t.Fatalf("good/unsupported must not fail, got %v", resp.BatchItemFailures)
	}
}

func TestProcessConcurrentDuplicateDelivery(t *testing.T) {
	fake := newFake()
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{}
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	body := readFixture(t, "runinstances-multi.json")
	resp, err := p.Process(context.Background(), batch(
		events.SQSMessage{MessageId: "dup-1", Body: body},
		events.SQSMessage{MessageId: "dup-2", Body: body},
		events.SQSMessage{MessageId: "dup-3", Body: body},
	))
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("duplicates should succeed, got failures %v", resp.BatchItemFailures)
	}
	// Exactly one tagging pass: two instance writes total, not six.
	if len(fake.instanceWrites) != 2 {
		t.Fatalf("duplicate delivery wrote %d instance tag operations, want 2 (one per instance)", len(fake.instanceWrites))
	}
}

func TestProcessThrottlingIsFailure(t *testing.T) {
	fake := newFake()
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{}
	fake.instanceErr["i-0aaaa111bbbb2222c"] = errors.New("ThrottlingException: Rate exceeded")
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, _ := p.Process(context.Background(), batch(events.SQSMessage{
		MessageId: "throttled", Body: readFixture(t, "runinstances-multi.json"),
	}))
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "throttled" {
		t.Fatalf("throttling must be a batch failure, got %+v", resp)
	}
}

func TestProcessConflictPreserved(t *testing.T) {
	fake := newFake()
	// Existing environment conflicts (prod vs desired dev); createdby missing.
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{"environment": "prod", "managedby": "tag-compliance"}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{"environment": "prod", "managedby": "tag-compliance"}
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, err := p.Process(context.Background(), batch(events.SQSMessage{
		MessageId: "m1", Body: readFixture(t, "runinstances-multi.json"),
	}))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("conflict resp=%+v err=%v", resp, err)
	}
	for _, w := range fake.instanceWrites {
		if _, bad := w.Tags["environment"]; bad {
			t.Fatalf("conflicting environment was overwritten: %v", w)
		}
		if w.Tags["createdby"] != "alice" {
			t.Fatalf("missing createdby not applied: %v", w)
		}
	}
}

func TestProcessUnmappedAccountSkipped(t *testing.T) {
	fake := newFake()
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp, err := p.Process(context.Background(), batch(events.SQSMessage{
		MessageId: "m1", Body: readFixture(t, "runinstances-unmapped.json"),
	}))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unmapped resp=%+v err=%v", resp, err)
	}
	if len(fake.instanceWrites) != 0 {
		t.Fatal("unmapped account must not be tagged")
	}
}

func TestProcessCancelledContextFailsAll(t *testing.T) {
	fake := newFake()
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return fake, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err := p.Process(ctx, batch(events.SQSMessage{
		MessageId: "m1", Body: readFixture(t, "runinstances-multi.json"),
	}))
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("cancelled batch should report all as failures, got %+v", resp)
	}
}

func TestProcessConcurrencyBounded(t *testing.T) {
	// Track max simultaneous GetInstanceTags calls with a slow fake.
	var current, maxSeen atomic.Int32
	fake := newFake()
	fake.instanceTags["i-0aaaa111bbbb2222c"] = map[string]string{}
	fake.instanceTags["i-0cccc333dddd4444e"] = map[string]string{}
	slow := &slowFake{fake: fake, current: &current, maxSeen: &maxSeen}
	p := New(testConfig(false), func(context.Context, string, string) (client.ResourceClient, error) {
		return slow, nil
	}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	// 10 distinct events (unique eventID), each needing 2 instance describes.
	var recs []events.SQSMessage
	for i := 0; i < 10; i++ {
		body := readFixture(t, "runinstances-multi.json")
		body = strings.Replace(body, "evt-runinstances-001", "evt-conc-"+string(rune('a'+i)), 1)
		recs = append(recs, events.SQSMessage{MessageId: "conc-" + string(rune('a'+i)), Body: body})
	}
	resp, err := p.Process(context.Background(), batch(recs...))
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %+v", resp.BatchItemFailures)
	}
	if got := maxSeen.Load(); got > 5 {
		t.Fatalf("concurrency bound violated: %d in flight, max 5", got)
	}
}

// slowFake wraps fakeClient, delaying GetInstanceTags to expose overlap.
type slowFake struct {
	fake    *fakeClient
	current *atomic.Int32
	maxSeen *atomic.Int32
}

var _ client.ResourceClient = (*slowFake)(nil)

func (s *slowFake) GetInstanceTags(ctx context.Context, id string) (map[string]string, bool, error) {
	n := s.current.Add(1)
	for {
		old := s.maxSeen.Load()
		if n <= old || s.maxSeen.CompareAndSwap(old, n) {
			break
		}
	}
	time.Sleep(10 * time.Millisecond)
	defer s.current.Add(-1)
	return s.fake.GetInstanceTags(ctx, id)
}
func (s *slowFake) TagInstances(ctx context.Context, ids []string, tags map[string]string) error {
	return s.fake.TagInstances(ctx, ids, tags)
}
func (s *slowFake) GetVolumeTags(ctx context.Context, id string) (map[string]string, error) {
	return s.fake.GetVolumeTags(ctx, id)
}
func (s *slowFake) TagVolume(ctx context.Context, id string, tags map[string]string) error {
	return s.fake.TagVolume(ctx, id, tags)
}
func (s *slowFake) GetDBInstanceTags(ctx context.Context, id string) (map[string]string, string, error) {
	return s.fake.GetDBInstanceTags(ctx, id)
}
func (s *slowFake) TagDBInstance(ctx context.Context, id, arn string, tags map[string]string) error {
	return s.fake.TagDBInstance(ctx, id, arn, tags)
}

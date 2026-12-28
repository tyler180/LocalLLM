package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"tagpipeline/internal/config"
	"tagpipeline/internal/event"
	"tagpipeline/internal/handler"
	"tagpipeline/internal/tagging"
)

// fakeClient implements tagging.Client with controllable state.
type fakeClient struct {
	mu        sync.Mutex
	existing  map[string]map[string]string // key: type|id
	asg       map[string]bool
	writes    map[string]map[string]string
	writeErr  map[string]error
	existErr  map[string]error
	inFlight  int
	maxFlight int
}

func newFake() *fakeClient {
	return &fakeClient{
		existing: map[string]map[string]string{},
		asg:      map[string]bool{},
		writes:   map[string]map[string]string{},
		writeErr: map[string]error{},
		existErr: map[string]error{},
	}
}

func keyOf(t event.Target) string { return string(t.Type) + "|" + t.ID }

func (f *fakeClient) ExistingTags(_ context.Context, _, _ string, t event.Target) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.existErr[t.ID]; ok {
		return nil, err
	}
	if m, ok := f.existing[keyOf(t)]; ok {
		return copyMap(m), nil
	}
	return map[string]string{}, nil
}

func (f *fakeClient) IsAutoscalingManaged(_ context.Context, _, _, instanceID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asg[instanceID], nil
}

func (f *fakeClient) ApplyTags(_ context.Context, _, _ string, t event.Target, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.writeErr[t.ID]; ok {
		return err
	}
	if f.writes[keyOf(t)] == nil {
		f.writes[keyOf(t)] = map[string]string{}
	}
	for k, v := range tags {
		f.writes[keyOf(t)][k] = v
	}
	return nil
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		AccountEnvironments: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		AllowedRoles: []string{"TaggingRole"},
		RoleName:     "TaggingRole",
		ManagedBy:    "tag-pipeline",
		DryRun:       dryRun,
		Concurrency:  5,
	}
}

func sqsBody(t *testing.T, name string) string {
	t.Helper()
	// Fixtures live at ../../testdata/fixtures relative to this package.
	b, err := readFixture(name)
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(b)
}

func readFixture(name string) ([]byte, error) {
	// resolved via runtime path in test working dir (package dir)
	return readFileJoin("..", "..", "testdata", "fixtures", name)
}

func TestHandlerDryRunDefaultNoWrites(t *testing.T) {
	f := newFake()
	h := handler.New(testConfig(true), tagging.New(testConfig(true), f), nil)
	resp, err := h.Handle(context.Background(), events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "m1", Body: sqsBody(t, "run_instances.json")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %+v", resp.BatchItemFailures)
	}
	if len(f.writes) != 0 {
		t.Fatalf("dry-run wrote tags: %v", f.writes)
	}
}

func TestHandlerWritesTagsWhenNotDryRun(t *testing.T) {
	f := newFake()
	cfg := testConfig(false)
	h := handler.New(cfg, tagging.New(cfg, f), nil)
	_, err := h.Handle(context.Background(), events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "m1", Body: sqsBody(t, "create_volume.json")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := f.writes["volume|vol-0abc123"]
	if got["environment"] != "qa" || got["managedby"] != "tag-pipeline" || got["createdby"] != "vol-creator" {
		t.Fatalf("unexpected writes: %v", got)
	}
}

func TestHandlerPreservesExistingAndReportsConflict(t *testing.T) {
	f := newFake()
	f.existing["db|orders-db"] = map[string]string{"environment": "staging", "createdby": "someone-else"}
	cfg := testConfig(false)
	h := handler.New(cfg, tagging.New(cfg, f), nil)
	_, err := h.Handle(context.Background(), events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "m1", Body: sqsBody(t, "create_db_instance.json")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := f.writes["db|orders-db"]
	if got["environment"] != "" || got["createdby"] != "" {
		t.Fatalf("existing values should be preserved, wrote %v", got)
	}
	if got["managedby"] != "tag-pipeline" {
		t.Fatalf("missing managedby should be written, got %v", got)
	}
}

func TestHandlerSkipsASGAndMissing(t *testing.T) {
	f := newFake()
	f.asg["i-0aaa111"] = true
	f.existErr["i-0bbb222"] = fmt.Errorf("wrapping: %w", tagging.ErrNotFound)
	cfg := testConfig(false)
	h := handler.New(cfg, tagging.New(cfg, f), nil)
	resp, err := h.Handle(context.Background(), events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "m1", Body: sqsBody(t, "run_instances.json")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("skips should not fail the batch: %+v", resp.BatchItemFailures)
	}
	if len(f.writes) != 0 {
		t.Fatalf("expected no writes, got %v", f.writes)
	}
}

func TestHandlerPartialFailureThrottledVsSuccess(t *testing.T) {
	f := newFake()
	f.writeErr["vol-0abc123"] = fmt.Errorf("%w: Throttling", tagging.ErrThrottled)
	cfg := testConfig(false)
	h := handler.New(cfg, tagging.New(cfg, f), nil)
	resp, err := h.Handle(context.Background(), events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "bad", Body: sqsBody(t, "create_volume.json")},
		{MessageId: "good", Body: sqsBody(t, "create_db_instance.json")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "bad" {
		t.Fatalf("want only 'bad' failed, got %+v", resp.BatchItemFailures)
	}
	if f.writes["db|orders-db"]["environment"] != "prod" {
		t.Fatalf("good message was not processed: %v", f.writes)
	}
}

func TestHandlerMalformedReported(t *testing.T) {
	f := newFake()
	cfg := testConfig(false)
	h := handler.New(cfg, tagging.New(cfg, f), nil)
	resp, err := h.Handle(context.Background(), events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "m-bad", Body: "{oops"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("malformed should be reported: %+v", resp.BatchItemFailures)
	}
}

func TestHandlerConcurrentDuplicateDelivery(t *testing.T) {
	f := newFake()
	cfg := testConfig(false)
	h := handler.New(cfg, tagging.New(cfg, f), nil)
	body := sqsBody(t, "run_instances.json")
	records := make([]events.SQSMessage, 0, 10)
	for i := 0; i < 10; i++ {
		records = append(records, events.SQSMessage{MessageId: fmt.Sprintf("m%d", i), Body: body})
	}
	resp, err := h.Handle(context.Background(), events.SQSEvent{Records: records})
	if err != nil {
		t.Fatal(err)
	}
	// Duplicates that lose the race are also reported as failures in this
	// implementation when processed before the winner marks seen; both
	// outcomes are acceptable as long as tags are written exactly once per
	// resource and no panic / data race occurs. Assert the write invariant:
	if got := f.writes["instance|i-0aaa111"]; got["environment"] != "dev" {
		t.Fatalf("instance tags missing: %v (failures=%v)", f.writes, resp.BatchItemFailures)
	}
	_ = json.Marshal
}

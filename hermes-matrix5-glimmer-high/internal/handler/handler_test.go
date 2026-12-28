package handler_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/handler"
)

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun:              dryRun,
		ManagedBy:           "platform-team",
		ExecutionAccountID:  "999988887777",
		MaxConcurrency:      5,
		AccountEnvironments: map[string]string{"111122223333": "dev", "444455556666": "prod"},
		RoleByAccount: map[string]string{
			"111122223333": "arn:aws:iam::111122223333:role/TagComplianceRole",
			"444455556666": "arn:aws:iam::444455556666:role/TagComplianceRole",
		},
	}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeClient simulates the AWS tagging APIs with in-memory state.
type fakeClient struct {
	mu          sync.Mutex
	states      map[string]handler.ResourceState
	applyCounts map[string]int
	applyErr    map[string]error
	describeErr map[string]error
	delay       time.Duration
	active      int
	maxActive   int
}

func newFake() *fakeClient {
	return &fakeClient{
		states:      map[string]handler.ResourceState{},
		applyCounts: map[string]int{},
		applyErr:    map[string]error{},
		describeErr: map[string]error{},
	}
}

func key(ref handler.ResourceRef) string { return ref.Service + "|" + ref.ResourceID }

func (f *fakeClient) Describe(_ context.Context, ref handler.ResourceRef) (handler.ResourceState, error) {
	f.mu.Lock()
	f.active++
	if f.active > f.maxActive {
		f.maxActive = f.active
	}
	f.mu.Unlock()
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer func() {
		f.active--
		f.mu.Unlock()
	}()
	if err, ok := f.describeErr[key(ref)]; ok {
		return handler.ResourceState{}, err
	}
	st, ok := f.states[key(ref)]
	if !ok {
		return handler.ResourceState{}, nil // not exists
	}
	// Return a copy so callers cannot mutate fake state.
	tags := make(map[string]string, len(st.Tags))
	for k, v := range st.Tags {
		tags[k] = v
	}
	st.Tags = tags
	return st, nil
}

func (f *fakeClient) Apply(_ context.Context, ref handler.ResourceRef, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.applyErr[key(ref)]; ok {
		return err
	}
	f.applyCounts[key(ref)]++
	st, ok := f.states[key(ref)]
	if !ok {
		st = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	}
	if st.Tags == nil {
		st.Tags = map[string]string{}
	}
	for k, v := range tags {
		st.Tags[k] = v
	}
	f.states[key(ref)] = st
	return nil
}

func (f *fakeClient) applyCount(ref handler.ResourceRef) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applyCounts[key(ref)]
}

func (f *fakeClient) tags(ref handler.ResourceRef) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.states[key(ref)]
	out := map[string]string{}
	for k, v := range st.Tags {
		out[k] = v
	}
	return out
}

func (f *fakeClient) maxActiveSeen() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxActive
}

func fixtureBody(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(b)
}

// makeEventBody builds a synthetic EventBridge/CloudTrail event body.
func makeEventBody(eventID, account, region, eventName, userName, responseElements string) string {
	return fmt.Sprintf(`{
  "version": "0", "id": %q, "detail-type": "AWS API Call via CloudTrail",
  "source": "aws.ec2", "account": %q, "time": "2026-12-28T12:00:00Z", "region": %q,
  "detail": {
    "eventVersion": "1.08",
    "userIdentity": {"type": "IAMUser", "principalId": "AIDEXAMPLE", "arn": "arn:aws:sts::%s:user/%s", "accountId": %q, "userName": %q},
    "eventTime": "2026-12-28T12:00:00Z",
    "eventSource": "ec2.amazonaws.com",
    "eventName": %q, "awsRegion": %q,
    "requestParameters": {},
    "responseElements": %s
  }
}`, eventID, account, region, account, userName, account, userName, eventName, region, responseElements)
}

func TestHandlerEC2MultipleInstances(t *testing.T) {
	fake := newFake()
	fake.states["ec2|i-0aaaa111"] = handler.ResourceState{Exists: true, Tags: map[string]string{"Name": "web"}}
	fake.states["ec2|i-0bbbb222"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())

	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "m1", Body: fixtureBody(t, "ec2_run_instances.json")},
	}})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("failures = %v, want none", failures)
	}
	for _, id := range []string{"i-0aaaa111", "i-0bbbb222"} {
		tags := fake.tags(handler.ResourceRef{Service: "ec2", ResourceID: id})
		if tags["environment"] != "dev" || tags["managedby"] != "platform-team" || tags["createdby"] != "alice" {
			t.Fatalf("%s tags = %v", id, tags)
		}
	}
	// Unrelated tag preserved.
	if fake.tags(handler.ResourceRef{Service: "ec2", ResourceID: "i-0aaaa111"})["Name"] != "web" {
		t.Fatal("existing unrelated tag lost")
	}
}

func TestHandlerDryRunDoesNotApply(t *testing.T) {
	fake := newFake()
	fake.states["ec2|i-0aaaa111"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	fake.states["ec2|i-0bbbb222"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	h := handler.New(testConfig(true), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "m1", Body: fixtureBody(t, "ec2_run_instances.json")},
	}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("err=%v failures=%v", err, failures)
	}
	if fake.applyCount(handler.ResourceRef{Service: "ec2", ResourceID: "i-0aaaa111"}) != 0 {
		t.Fatal("dry-run must not call Apply")
	}
}

func TestHandlerAssumedRoleAndRDS(t *testing.T) {
	fake := newFake()
	fake.states["ec2|i-0cccc333"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	fake.states["rds|app-db"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "m1", Body: fixtureBody(t, "ec2_run_instances_assumed_role.json")},
		{MessageID: "m2", Body: fixtureBody(t, "rds_create_db_instance.json")},
	}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("err=%v failures=%v", err, failures)
	}
	if got := fake.tags(handler.ResourceRef{Service: "ec2", ResourceID: "i-0cccc333"})["createdby"]; got != "deploy-session-42" {
		t.Fatalf("assumed-role createdby = %q", got)
	}
	rdsTags := fake.tags(handler.ResourceRef{Service: "rds", ResourceID: "app-db"})
	if rdsTags["environment"] != "prod" || rdsTags["createdby"] != "db-session-7" {
		t.Fatalf("rds tags = %v", rdsTags)
	}
}

func TestHandlerEBS(t *testing.T) {
	fake := newFake()
	fake.states["ebs|vol-0123456789abcdef0"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "m1", Body: fixtureBody(t, "ebs_create_volume.json")},
	}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("err=%v failures=%v", err, failures)
	}
	tags := fake.tags(handler.ResourceRef{Service: "ebs", ResourceID: "vol-0123456789abcdef0"})
	if tags["environment"] != "dev" || tags["createdby"] != "bob" {
		t.Fatalf("ebs tags = %v", tags)
	}
}

func TestHandlerDuplicateDeliveryConcurrent(t *testing.T) {
	fake := newFake()
	fake.delay = 20 * time.Millisecond
	fake.states["ec2|i-0aaaa111"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	fake.states["ec2|i-0bbbb222"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	body := fixtureBody(t, "ec2_run_instances.json")
	var records []handler.SQSRecord
	for i := 0; i < 4; i++ {
		records = append(records, handler.SQSRecord{MessageID: fmt.Sprintf("m%d", i), Body: body})
	}
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: records})
	if err != nil || len(failures) != 0 {
		t.Fatalf("err=%v failures=%v", err, failures)
	}
	for _, id := range []string{"i-0aaaa111", "i-0bbbb222"} {
		if got := fake.applyCount(handler.ResourceRef{Service: "ec2", ResourceID: id}); got != 1 {
			t.Fatalf("%s Apply count = %d, want exactly 1 under duplicate delivery", id, got)
		}
	}
}

func TestHandlerMixedSuccessAndFailure(t *testing.T) {
	fake := newFake()
	fake.states["ec2|i-good"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	fake.states["ec2|i-throttled"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	fake.applyErr["ec2|i-throttled"] = errors.New("Throttling: Rate exceeded")
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "good", Body: makeEventBody("e-good", "111122223333", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-good"}]}}`)},
		{MessageID: "throttled", Body: makeEventBody("e-throttled", "111122223333", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-throttled"}]}}`)},
		{MessageID: "malformed", Body: fixtureBody(t, "malformed.json")},
	}})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(failures) != 1 || failures[0].ItemIdentifier != "throttled" {
		t.Fatalf("failures = %v, want only [throttled]", failures)
	}
	if got := fake.tags(handler.ResourceRef{Service: "ec2", ResourceID: "i-good"})["environment"]; got != "dev" {
		t.Fatalf("good instance not tagged: %v", fake.tags(handler.ResourceRef{Service: "ec2", ResourceID: "i-good"}))
	}
}

func TestHandlerSkipsAutoScalingMissingAndConflictPreserves(t *testing.T) {
	fake := newFake()
	// ASG-managed instance.
	fake.states["ec2|i-asg"] = handler.ResourceState{Exists: true, Tags: map[string]string{}, AutoScalingManaged: true}
	// Missing resource: no state entry.
	// Conflict: environment already qa, desired dev.
	fake.states["ec2|i-conflict"] = handler.ResourceState{Exists: true, Tags: map[string]string{"environment": "qa"}}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "asg", Body: makeEventBody("e-asg", "111122223333", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-asg"}]}}`)},
		{MessageID: "missing", Body: makeEventBody("e-missing", "111122223333", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-missing"}]}}`)},
		{MessageID: "conflict", Body: makeEventBody("e-conflict", "111122223333", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-conflict"}]}}`)},
	}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("err=%v failures=%v", err, failures)
	}
	if fake.applyCount(handler.ResourceRef{Service: "ec2", ResourceID: "i-asg"}) != 0 {
		t.Fatal("ASG-managed instance must not be tagged")
	}
	if fake.applyCount(handler.ResourceRef{Service: "ec2", ResourceID: "i-missing"}) != 0 {
		t.Fatal("missing resource must not be tagged")
	}
	tags := fake.tags(handler.ResourceRef{Service: "ec2", ResourceID: "i-conflict"})
	if tags["environment"] != "qa" {
		t.Fatalf("conflicting environment overwritten: %v", tags)
	}
	if tags["managedby"] != "platform-team" || tags["createdby"] != "alice" {
		t.Fatalf("non-conflicting tags not applied: %v", tags)
	}
}

func TestHandlerUnknownAccountAndDisallowedRole(t *testing.T) {
	fake := newFake()
	cfg := testConfig(false)
	h := handler.New(cfg, func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	// Unknown account: retryable (batch failure).
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "unknown", Body: makeEventBody("e-unknown", "555566667777", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-x"}]}}`)},
	}})
	if err != nil || len(failures) != 1 || failures[0].ItemIdentifier != "unknown" {
		t.Fatalf("unknown account: err=%v failures=%v", err, failures)
	}
	// Account mapped for environment but no role in the allowlist.
	cfg2 := testConfig(false)
	cfg2.AccountEnvironments["555566667777"] = "dev"
	// RoleByAccount deliberately does not contain 555566667777.
	h2 := handler.New(cfg2, func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err = h2.Handle(context.Background(), handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "norole", Body: makeEventBody("e-norole", "555566667777", "us-east-1", "RunInstances", "alice", `{"instancesSet":{"items":[{"instanceId":"i-y"}]}}`)},
	}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("disallowed role must be permanent (no batch failure): err=%v failures=%v", err, failures)
	}
	if fake.applyCount(handler.ResourceRef{Service: "ec2", ResourceID: "i-y"}) != 0 {
		t.Fatal("disallowed role must not tag")
	}
}

func TestHandlerCancelledContext(t *testing.T) {
	fake := newFake()
	fake.states["ec2|i-0aaaa111"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	fake.states["ec2|i-0bbbb222"] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Handle(ctx, handler.SQSEvent{Records: []handler.SQSRecord{
		{MessageID: "m1", Body: fixtureBody(t, "ec2_run_instances.json")},
	}}); err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if fake.applyCount(handler.ResourceRef{Service: "ec2", ResourceID: "i-0aaaa111"}) != 0 {
		t.Fatal("cancelled context must not apply tags")
	}
}

func TestHandlerConcurrencyBoundedToFive(t *testing.T) {
	fake := newFake()
	fake.delay = 30 * time.Millisecond
	var records []handler.SQSRecord
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("i-%02d", i)
		fake.states["ec2|"+id] = handler.ResourceState{Exists: true, Tags: map[string]string{}}
		records = append(records, handler.SQSRecord{
			MessageID: fmt.Sprintf("m%d", i),
			Body:      makeEventBody(fmt.Sprintf("e-%d", i), "111122223333", "us-east-1", "RunInstances", "alice", fmt.Sprintf(`{"instancesSet":{"items":[{"instanceId":%q}]}}`, id)),
		})
	}
	h := handler.New(testConfig(false), func(context.Context, string, string) (handler.TagClient, error) {
		return fake, nil
	}, quietLogger())
	failures, err := h.Handle(context.Background(), handler.SQSEvent{Records: records})
	if err != nil || len(failures) != 0 {
		t.Fatalf("err=%v failures=%v", err, failures)
	}
	if got := fake.maxActiveSeen(); got > 5 {
		t.Fatalf("concurrency exceeded bound: maxActive=%d", got)
	}
}

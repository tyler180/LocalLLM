package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"

	awslambdaevents "github.com/aws/aws-lambda-go/events"
	"github.com/aws/smithy-go"

	"tagcompliance/internal/awsapi"
	"tagcompliance/internal/config"
)

// fakeEC2 implements awsapi.EC2API with programmable behavior.
type fakeEC2 struct {
	mu          sync.Mutex
	instances   map[string][]awsapi.Tag
	volumes     map[string][]awsapi.Tag
	notFound    map[string]bool
	throttleFor map[string]int // resource ID -> remaining throttle errors
	applied     map[string][]awsapi.Tag
	callOrder   []string
}

func newFakeEC2() *fakeEC2 {
	return &fakeEC2{
		instances:   map[string][]awsapi.Tag{},
		volumes:     map[string][]awsapi.Tag{},
		notFound:    map[string]bool{},
		throttleFor: map[string]int{},
		applied:     map[string][]awsapi.Tag{},
	}
}

var errThrottle = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"}

func (f *fakeEC2) DescribeInstances(_ context.Context, ids []string) ([]awsapi.TaggedResource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []awsapi.TaggedResource
	for _, id := range ids {
		if f.notFound[id] {
			return nil, &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: id}
		}
		out = append(out, awsapi.TaggedResource{ID: id, Tags: f.instances[id]})
	}
	return out, nil
}

func (f *fakeEC2) DescribeVolumes(_ context.Context, ids []string) ([]awsapi.TaggedResource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []awsapi.TaggedResource
	for _, id := range ids {
		if f.notFound[id] {
			return nil, &smithy.GenericAPIError{Code: "InvalidVolume.NotFound", Message: id}
		}
		out = append(out, awsapi.TaggedResource{ID: id, Tags: f.volumes[id]})
	}
	return out, nil
}

func (f *fakeEC2) CreateTags(_ context.Context, ids []string, tags []awsapi.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		if n, ok := f.throttleFor[id]; ok && n > 0 {
			f.throttleFor[id] = n - 1
			f.callOrder = append(f.callOrder, "throttle:"+id)
			return errThrottle
		}
		f.applied[id] = append(f.applied[id], tags...)
		f.callOrder = append(f.callOrder, "create:"+id)
	}
	return nil
}

func (f *fakeEC2) appliedTags(id string) []awsapi.Tag {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied[id]
}

// fakeRDS implements awsapi.RDSDAPI.
type fakeRDS struct {
	mu        sync.Mutex
	instances map[string]awsapi.TaggedResource
	throttle  int
	applied   map[string][]awsapi.Tag
}

func newFakeRDS() *fakeRDS {
	return &fakeRDS{instances: map[string]awsapi.TaggedResource{}, applied: map[string][]awsapi.Tag{}}
}

func (f *fakeRDS) DescribeDBInstances(_ context.Context, ids []string) ([]awsapi.TaggedResource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []awsapi.TaggedResource
	for _, id := range ids {
		if r, ok := f.instances[id]; ok {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeRDS) AddTagsToResource(_ context.Context, arn string, tags []awsapi.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.throttle > 0 {
		f.throttle--
		return errThrottle
	}
	f.applied[arn] = append(f.applied[arn], tags...)
	return nil
}

// fakeFactory implements awsapi.ClientFactory.
type fakeFactory struct {
	mu  sync.Mutex
	ec2 *fakeEC2
	rds *fakeRDS
	err error
}

func (f *fakeFactory) EC2(context.Context, string, string) (awsapi.EC2API, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.ec2, nil
}

func (f *fakeFactory) RDS(context.Context, string, string) (awsapi.RDSDAPI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.rds, nil
}

func testConfig() config.Config {
	cfg, err := config.FromEnv(func(k string) string {
		switch k {
		case "TAG_ACCOUNT_ENV_MAP":
			return `{"111111111111":"dev","222222222222":"qa","333333333333":"prod"}`
		case "TAG_DRY_RUN":
			return "false"
		case "TAG_RETRY_BASE_DELAY_MS":
			return "1"
		default:
			return ""
		}
	})
	if err != nil {
		panic(err)
	}
	return cfg
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// envelope builds an SQS record wrapping an EventBridge/CloudTrail envelope.
func envelope(t *testing.T, messageID, envelopeID, eventName, account, region string, responseElements any) awslambdaevents.SQSMessage {
	t.Helper()
	detail := map[string]any{
		"eventName": eventName,
		"eventID":   "ct-" + envelopeID,
		"awsRegion": region,
		"userIdentity": map[string]any{
			"type": "AssumedRole",
			"arn":  "arn:aws:sts::" + account + ":assumed-role/TestRole/sess",
		},
		"responseElements": responseElements,
	}
	env := map[string]any{
		"id":          envelopeID,
		"detail-type": "AWS API Call via CloudTrail",
		"source":      "aws.ec2",
		"account":     account,
		"region":      region,
		"detail":      detail,
	}
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return awslambdaevents.SQSMessage{
		MessageId: messageID,
		Body:      string(body),
	}
}

func runInstancesResponse(ids ...string) map[string]any {
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		items = append(items, map[string]any{"instanceId": id})
	}
	return map[string]any{"instancesSet": map[string]any{"items": items}}
}

func TestBatchTagsCreatedResources(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-1"] = nil
	rds := newFakeRDS()
	rds.instances["db-1"] = awsapi.TaggedResource{
		ID:   "db-1",
		ARN:  "arn:aws:rds:us-east-1:111111111111:db:db-1",
		Tags: nil,
	}
	factory := &fakeFactory{ec2: ec2, rds: rds}

	cfg := testConfig()
	p := NewProcessor(cfg, factory, quietLogger())

	msgs := []awslambdaevents.SQSMessage{
		envelope(t, "m1", "e1", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-1")),
		envelope(t, "m2", "e2", "CreateDBInstance", "111111111111", "us-east-1",
			map[string]any{"dBInstance": map[string]any{"dBInstanceIdentifier": "db-1"}}),
	}
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: msgs})
	if err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %+v", resp.BatchItemFailures)
	}

	tags := ec2.appliedTags("i-1")
	got := tagMap(tags)
	if got["environment"] != "dev" {
		t.Errorf("environment = %q, want dev", got["environment"])
	}
	if got["createdby"] != "assumed-role/TestRole" {
		t.Errorf("createdby = %q", got["createdby"])
	}
	if got["managedby"] != cfg.ManagedByValue {
		t.Errorf("managedby = %q", got["managedby"])
	}

	rdstags := tagMap(rds.applied["arn:aws:rds:us-east-1:111111111111:db:db-1"])
	if rdstags["environment"] != "dev" || rdstags["createdby"] != "assumed-role/TestRole" {
		t.Errorf("rds tags = %v", rdstags)
	}
}

func tagMap(tags []awsapi.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range tags {
		m[t.Key] = t.Value
	}
	return m
}

func TestDryRunDoesNotTag(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-1"] = nil
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}

	cfg := testConfig()
	cfg.DryRun = true
	p := NewProcessor(cfg, factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-1"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %+v", resp.BatchItemFailures)
	}
	if len(ec2.appliedTags("i-1")) != 0 {
		t.Errorf("dry run applied tags: %v", ec2.appliedTags("i-1"))
	}
}

func TestPreservesExistingTagsAndReportsConflicts(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-1"] = []awsapi.Tag{
		{Key: "environment", Value: "qa"}, // conflicts with dev mapping
		{Key: "team", Value: "platform"},  // unrelated tag, must be preserved
	}
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-1"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %+v", resp.BatchItemFailures)
	}
	applied := tagMap(ec2.appliedTags("i-1"))
	if _, ok := applied["environment"]; ok {
		t.Error("pipeline must not overwrite existing environment tag")
	}
	if applied["createdby"] == "" || applied["managedby"] == "" {
		t.Errorf("missing tags should still be added: %v", applied)
	}
}

func TestSkipsASGManagedInstances(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-asg"] = []awsapi.Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}}
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-asg"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %+v", resp.BatchItemFailures)
	}
	if len(ec2.appliedTags("i-asg")) != 0 {
		t.Error("ASG-managed instance should not be tagged")
	}
}

func TestMalformedMessageIsDroppedNotFailed(t *testing.T) {
	factory := &fakeFactory{ec2: newFakeEC2(), rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	msgs := []awslambdaevents.SQSMessage{
		{MessageId: "bad1", Body: `{not json`},
		{MessageId: "bad2", Body: `{"id":"x"}`},
	}
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: msgs})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("malformed messages should be dropped, got failures: %+v", resp.BatchItemFailures)
	}
}

func TestMixedBatchPartialFailures(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-ok"] = nil
	// i-throttle always throttles (beyond max retries)
	ec2.throttleFor["i-throttle"] = 100
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}

	cfg := testConfig()
	cfg.MaxRetries = 2
	p := NewProcessor(cfg, factory, quietLogger())

	msgs := []awslambdaevents.SQSMessage{
		envelope(t, "m-ok", "e-ok", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-ok")),
		envelope(t, "m-throttle", "e-throttle", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-throttle")),
		envelope(t, "m-gone", "e-gone", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-deleted")),
	}
	// i-deleted no longer exists: must be dropped, not failed.
	ec2.notFound["i-deleted"] = true

	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: msgs})
	if err != nil {
		t.Fatal(err)
	}
	failures := map[string]bool{}
	for _, f := range resp.BatchItemFailures {
		failures[f.ItemIdentifier] = true
	}
	if !failures["m-throttle"] {
		t.Errorf("throttled message should be a batch item failure: %+v", resp.BatchItemFailures)
	}
	if failures["m-ok"] {
		t.Error("successful message must not be a failure")
	}
	if failures["m-gone"] {
		t.Error("deleted-resource message must be dropped, not failed")
	}
	if len(ec2.appliedTags("i-ok")) == 0 {
		t.Error("i-ok should have been tagged")
	}
}

func TestNotFoundResourceIsDropped(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.notFound["i-gone"] = true
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-gone"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("deleted resource should not fail the message: %+v", resp.BatchItemFailures)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-dup"] = nil
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	// Same envelope delivered 8 times concurrently (simulates SQS
	// at-least-once redelivery). Exactly one should tag.
	const n = 8
	var wg sync.WaitGroup
	results := make([]awslambdaevents.SQSEventResponse, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			msg := envelope(t, fmt.Sprintf("m-dup-%d", i), "e-dup", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-dup"))
			results[i], errs[i] = p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
		if len(results[i].BatchItemFailures) != 0 {
			t.Fatalf("goroutine %d failures: %+v", i, results[i].BatchItemFailures)
		}
	}
	if got := len(ec2.appliedTags("i-dup")); got != 3 {
		// environment + createdby + managedby, applied exactly once
		t.Errorf("applied tag count = %d, want 3 (single application)", got)
	}
}

func TestThrottlingRetriesThenSucceeds(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-retry"] = nil
	ec2.throttleFor["i-retry"] = 2 // fails twice, succeeds on third attempt
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}

	cfg := testConfig()
	cfg.MaxRetries = 3
	p := NewProcessor(cfg, factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "111111111111", "us-east-1", runInstancesResponse("i-retry"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("should succeed after retries: %+v", resp.BatchItemFailures)
	}
	if len(ec2.appliedTags("i-retry")) == 0 {
		t.Error("tags should be applied after retry")
	}
}

func TestCancellationStopsBatch(t *testing.T) {
	ec2 := newFakeEC2()
	for _, id := range []string{"i-1", "i-2", "i-3", "i-4", "i-5", "i-6", "i-7", "i-8"} {
		ec2.instances[id] = nil
	}
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before processing

	var msgs []awslambdaevents.SQSMessage
	for i := 1; i <= 8; i++ {
		msgs = append(msgs, envelope(t, fmt.Sprintf("m-%d", i), fmt.Sprintf("e-%d", i), "RunInstances", "111111111111", "us-east-1", runInstancesResponse(fmt.Sprintf("i-%d", i))))
	}
	resp, err := p.HandleBatch(ctx, awslambdaevents.SQSEvent{Records: msgs})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(resp.BatchItemFailures) != 8 {
		t.Errorf("all 8 messages should be reported for redelivery, got %d", len(resp.BatchItemFailures))
	}
}

func TestRoleNotAllowedFailsToDLQ(t *testing.T) {
	factory := &fakeFactory{err: fmt.Errorf("%w: arn:aws:iam::999999999999:role/TagComplianceRole", awsapi.ErrRoleNotAllowed)}
	p := NewProcessor(testConfig(), factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "999999999999", "us-east-1", runInstancesResponse("i-1"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "m1" {
		t.Errorf("expected m1 to fail for DLQ: %+v", resp.BatchItemFailures)
	}
}

func TestUnmappedAccountStillTagsOtherRequirements(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-unmapped"] = nil
	factory := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	p := NewProcessor(testConfig(), factory, quietLogger())

	msg := envelope(t, "m1", "e1", "RunInstances", "999999999999", "us-east-1", runInstancesResponse("i-unmapped"))
	resp, err := p.HandleBatch(context.Background(), awslambdaevents.SQSEvent{Records: []awslambdaevents.SQSMessage{msg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %+v", resp.BatchItemFailures)
	}
	got := tagMap(ec2.appliedTags("i-unmapped"))
	if _, ok := got["environment"]; ok {
		t.Error("environment must not be applied for unmapped account")
	}
	if got["createdby"] == "" {
		t.Error("createdby should still be applied")
	}
}

package handler

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/logging"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
	"github.com/example/tag-compliance-pipeline/internal/testsupport/fakes"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func newTestConfig() *config.Config {
	return &config.Config{
		LambdaAccountID:    "111111111111",
		DefaultEnvironment: "dev",
		AccountEnvironments: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		CrossAccountRoles: map[string]string{
			"arn:aws:iam::333333333333:role/TagPipelineRole": "333333333333",
		},
		ManagedByValue: "tag-compliance-pipeline",
		DryRun:         true,
		MaxConcurrency: 5,
		MaxAttempts:    3,
		RequiredTags:   []string{"environment", "createdby", "managedby"},
	}
}

func newTestProcessor(cfg *config.Config, client tagger.ResourceClient) (*Processor, *bytes.Buffer) {
	var buf bytes.Buffer
	log := logging.New(&buf)
	planner := &tagger.Planner{
		EnvironmentFn:  cfg.EnvironmentFor,
		ManagedByValue: cfg.ManagedByValue,
		RequiredTags:   cfg.RequiredTags,
		DryRun:         cfg.DryRun,
	}
	applier := &tagger.Applier{Client: client, DryRun: cfg.DryRun, MaxAttempts: cfg.MaxAttempts}
	return &Processor{Cfg: cfg, Log: log, Planner: planner, Applier: applier, Client: client}, &buf
}

func sqsMsg(id, body string) events.SQSMessage {
	return events.SQSMessage{MessageId: id, Body: body}
}

func TestHandleBatchRunInstancesMultiTagsAllInstances(t *testing.T) {
	cfg := newTestConfig()
	client := fakes.New()
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111")
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0bbb2222222222222")
	p, _ := newTestProcessor(cfg, client)

	batch := events.SQSEvent{Records: []events.SQSMessage{sqsMsg("m1", readFixture(t, "run-instances-multi.json"))}}
	resp, err := p.HandleBatch(context.Background(), batch)
	if err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("unexpected failures: %+v", resp.BatchItemFailures)
	}
	// Dry run: no CreateTags calls, but Describe happened for both instances.
	if len(client.CreateTagsCalls) != 0 {
		t.Errorf("dry run should not call CreateTags, got %d", len(client.CreateTagsCalls))
	}
	if len(client.DescribeCalls) != 2 {
		t.Errorf("DescribeCalls = %d, want 2", len(client.DescribeCalls))
	}
}

func TestHandleBatchEnforcesTagsInApplyMode(t *testing.T) {
	cfg := newTestConfig()
	cfg.DryRun = false
	client := fakes.New()
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111",
		tagger.Tag{Key: "Name", Value: "web"})
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0bbb2222222222222")
	p, _ := newTestProcessor(cfg, client)

	batch := events.SQSEvent{Records: []events.SQSMessage{sqsMsg("m1", readFixture(t, "run-instances-multi.json"))}}
	if _, err := p.HandleBatch(context.Background(), batch); err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}

	tags := client.AppliedTags("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111")
	got := map[string]string{}
	for _, tg := range tags {
		got[tg.Key] = tg.Value
	}
	if got["Name"] != "web" {
		t.Errorf("existing tag not preserved: %v", tags)
	}
	if got["environment"] != "dev" {
		t.Errorf("environment = %q", got["environment"])
	}
	if got["createdby"] != "assumed-role/OrgRole/deploy-session" {
		t.Errorf("createdby = %q", got["createdby"])
	}
	if got["managedby"] != "tag-compliance-pipeline" {
		t.Errorf("managedby = %q", got["managedby"])
	}
}

func TestHandleBatchCrossAccountRoleUsed(t *testing.T) {
	cfg := newTestConfig()
	client := fakes.New()
	client.Put("333333333333", "us-west-2", tagger.KindRDSDB, "orders-db-prod-01")
	p, _ := newTestProcessor(cfg, client)

	batch := events.SQSEvent{Records: []events.SQSMessage{sqsMsg("m1", readFixture(t, "create-db-instance.json"))}}
	if _, err := p.HandleBatch(context.Background(), batch); err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(client.DescribeCalls) != 1 {
		t.Fatalf("DescribeCalls = %d", len(client.DescribeCalls))
	}
	if client.DescribeCalls[0].RoleARN != "arn:aws:iam::333333333333:role/TagPipelineRole" {
		t.Errorf("RoleARN = %q", client.DescribeCalls[0].RoleARN)
	}
	if client.DescribeCalls[0].Account != "333333333333" {
		t.Errorf("Account = %q", client.DescribeCalls[0].Account)
	}
}

func TestHandleBatchUnallowlistedAccountSkipped(t *testing.T) {
	cfg := newTestConfig()
	client := fakes.New()
	p, buf := newTestProcessor(cfg, client)

	// Event from account 999999999999 (no role configured).
	body := `{"id":"x","source":"aws.cloudtrail","detail":{"eventID":"e1","eventName":"CreateVolume","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::999999999999:user/x","accountId":"999999999999"},"responseElements":{"volumeSet":{"items":[{"volumeId":"vol-1"}]}}}}`
	batch := events.SQSEvent{Records: []events.SQSMessage{sqsMsg("m1", body)}}
	resp, err := p.HandleBatch(context.Background(), batch)
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if len(client.DescribeCalls) != 0 {
		t.Errorf("should not describe resources in unallowlisted account")
	}
	if !bytes.Contains(buf.Bytes(), []byte("no_cross_account_role")) {
		t.Errorf("expected no_cross_account_role log, got: %s", buf.String())
	}
}

func TestHandleBatchSkipsAutoScalingInstances(t *testing.T) {
	cfg := newTestConfig()
	cfg.DryRun = false
	client := fakes.New()
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0eee5555555555555",
		tagger.Tag{Key: "aws:autoscaling:groupName", Value: "web-asg"})
	p, _ := newTestProcessor(cfg, client)

	batch := events.SQSEvent{Records: []events.SQSMessage{sqsMsg("m1", readFixture(t, "run-instances-asg.json"))}}
	if _, err := p.HandleBatch(context.Background(), batch); err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(client.CreateTagsCalls) != 0 {
		t.Errorf("ASG-managed instance should not be tagged, got %d calls", len(client.CreateTagsCalls))
	}
}

func TestHandleBatchMixedSuccessAndFailure(t *testing.T) {
	cfg := newTestConfig()
	cfg.DryRun = false
	cfg.MaxAttempts = 2
	client := fakes.New()
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111")
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0bbb2222222222222")

	// Fail CreateTags only for the volume resource, so the batch is mixed:
	// some items succeed, the throttled one must be reported as a failure.
	client.ErrFor = map[string]error{
		"vol-0ccc3333333333333": &tagger.ThrottleError{Op: "CreateTags"},
	}

	p, _ := newTestProcessor(cfg, client)

	// Same-account volume event: CreateTags will throttle permanently (see
	// FailFirstN above), so this batch item must be reported as a failure.
	sameAccountVolume := `{"id":"v","source":"aws.cloudtrail","detail":{"eventID":"ev","eventName":"CreateVolume","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/bot","accountId":"111111111111"},"responseElements":{"volumeSet":{"items":[{"volumeId":"vol-0ccc3333333333333"}]}}}}`
	client.Put("111111111111", "us-east-1", tagger.KindEC2Volume, "vol-0ccc3333333333333")

	batch := events.SQSEvent{Records: []events.SQSMessage{
		sqsMsg("m-ok", readFixture(t, "run-instances-multi.json")),
		sqsMsg("m-volume", sameAccountVolume),
		sqsMsg("m-malformed", readFixture(t, "malformed.json")),
		sqsMsg("m-unrelated", readFixture(t, "unrelated-event.json")),
	}}
	resp, err := p.HandleBatch(context.Background(), batch)
	if err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}

	failIDs := map[string]bool{}
	for _, f := range resp.BatchItemFailures {
		failIDs[f.ItemIdentifier] = true
	}
	if !failIDs["m-volume"] {
		t.Errorf("volume item (throttled) should be reported as failure, got %+v", resp.BatchItemFailures)
	}
	for _, id := range []string{"m-ok", "m-malformed", "m-unrelated"} {
		if failIDs[id] {
			t.Errorf("%s should not be a failure", id)
		}
	}
}

func TestHandleBatchConcurrentDuplicateDeliveryIsIdempotent(t *testing.T) {
	cfg := newTestConfig()
	cfg.DryRun = false
	client := fakes.New()
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111")
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0bbb2222222222222")
	p, _ := newTestProcessor(cfg, client)

	body := readFixture(t, "run-instances-multi.json")
	// Simulate SQS at-least-once duplicate delivery: 8 concurrent copies.
	records := make([]events.SQSMessage, 8)
	for i := range records {
		records[i] = sqsMsg(fmt.Sprintf("dup-%d", i), body)
	}
	var wg sync.WaitGroup
	var failCount int64
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(start int) {
			defer wg.Done()
			batch := events.SQSEvent{Records: records[start : start+2]}
			resp, err := p.HandleBatch(context.Background(), batch)
			if err != nil {
				t.Errorf("HandleBatch: %v", err)
				return
			}
			atomic.AddInt64(&failCount, int64(len(resp.BatchItemFailures)))
		}(i * 2)
	}
	wg.Wait()

	if failCount != 0 {
		t.Errorf("duplicates should not fail, got %d failures", failCount)
	}
	// Tags must be present exactly once per key (merge semantics), and the
	// pipeline must have completed for every resource.
	for _, id := range []string{"i-0aaa1111111111111", "i-0bbb2222222222222"} {
		tags := client.AppliedTags("111111111111", "us-east-1", tagger.KindEC2Instance, id)
		seen := map[string]int{}
		for _, tg := range tags {
			seen[tg.Key]++
		}
		for _, k := range []string{"environment", "createdby", "managedby"} {
			if seen[k] != 1 {
				t.Errorf("resource %s key %s appears %d times (tags=%v)", id, k, seen[k], tags)
			}
		}
	}
}

func TestHandleBatchConcurrencyBounded(t *testing.T) {
	cfg := newTestConfig()
	cfg.MaxConcurrency = 3
	gated := &gatedClient{inner: fakes.New(), cur: new(int32), maxSeen: new(int32)}
	p, _ := newTestProcessor(cfg, gated)

	body := readFixture(t, "run-instances-multi.json")
	records := make([]events.SQSMessage, 6)
	for i := range records {
		records[i] = sqsMsg(fmt.Sprintf("c-%d", i), body)
	}
	// Seed resources so describes succeed.
	gated.inner.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111")
	gated.inner.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0bbb2222222222222")

	resp, err := p.HandleBatch(context.Background(), events.SQSEvent{Records: records})
	if err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("unexpected failures: %+v", resp.BatchItemFailures)
	}
	if got := atomic.LoadInt32(gated.maxSeen); got > 3 {
		t.Errorf("max concurrency observed %d, want <= 3", got)
	}
	if got := atomic.LoadInt32(gated.maxSeen); got < 1 {
		t.Errorf("expected at least one describe, observed max %d", got)
	}
}

// gatedClient tracks observed concurrency of Describe calls.
type gatedClient struct {
	inner   *fakes.ResourceClient
	cur     *int32
	maxSeen *int32
}

func (g *gatedClient) Describe(ctx context.Context, account, roleARN, region string, kind tagger.ResourceKind, id string) (*tagger.TaggedResource, error) {
	cur := atomic.AddInt32(g.cur, 1)
	for {
		old := atomic.LoadInt32(g.maxSeen)
		if cur <= old || atomic.CompareAndSwapInt32(g.maxSeen, old, cur) {
			break
		}
	}
	defer atomic.AddInt32(g.cur, -1)
	// Hold the slot briefly so concurrent workers actually overlap.
	time.Sleep(2 * time.Millisecond)
	return g.inner.Describe(ctx, account, roleARN, region, kind, id)
}

func (g *gatedClient) CreateTags(ctx context.Context, account, roleARN, region string, kind tagger.ResourceKind, id string, tags []tagger.Tag) error {
	return g.inner.CreateTags(ctx, account, roleARN, region, kind, id, tags)
}

func TestHandleBatchCancellationReportsFailures(t *testing.T) {
	cfg := newTestConfig()
	client := fakes.New()
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0aaa1111111111111")
	client.Put("111111111111", "us-east-1", tagger.KindEC2Instance, "i-0bbb2222222222222")
	p, _ := newTestProcessor(cfg, client)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before processing

	batch := events.SQSEvent{Records: []events.SQSMessage{
		sqsMsg("m1", readFixture(t, "run-instances-multi.json")),
		sqsMsg("m2", readFixture(t, "create-volume.json")),
	}}
	resp, err := p.HandleBatch(ctx, batch)
	if err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 2 {
		t.Errorf("expected both items reported as failures on cancellation, got %+v", resp.BatchItemFailures)
	}
	if len(client.DescribeCalls) != 0 {
		t.Errorf("no work should happen after cancellation, got %d describes", len(client.DescribeCalls))
	}
}

func TestHandleBatchMissingResourceNotFailed(t *testing.T) {
	cfg := newTestConfig()
	client := fakes.New() // nothing seeded: resources missing
	p, buf := newTestProcessor(cfg, client)

	batch := events.SQSEvent{Records: []events.SQSMessage{sqsMsg("m1", readFixture(t, "run-instances-multi.json"))}}
	resp, err := p.HandleBatch(context.Background(), batch)
	if err != nil {
		t.Fatalf("HandleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("missing resources should not fail items: %+v", resp.BatchItemFailures)
	}
	if !bytes.Contains(buf.Bytes(), []byte("resource_not_found")) {
		t.Errorf("expected resource_not_found log, got: %s", buf.String())
	}
}

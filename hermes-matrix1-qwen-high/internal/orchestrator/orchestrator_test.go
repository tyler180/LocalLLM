package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	smithy "github.com/aws/smithy-go"

	"github.com/example/tag-compliance-pipeline/internal/remediate"
	"github.com/example/tag-compliance-pipeline/internal/tags"
)

// --- fakes (offline; no AWS contact) ---

type recordEC2 struct {
	mu          sync.Mutex
	calls       []string
	failFor     map[string]error // resource id -> error
	delay       time.Duration
	inFlight    int32
	maxInFlight int32
}

func (f *recordEC2) noteStart() {
	cur := atomic.AddInt32(&f.inFlight, 1)
	for {
		max := atomic.LoadInt32(&f.maxInFlight)
		if cur <= max {
			break
		}
		if atomic.CompareAndSwapInt32(&f.maxInFlight, max, cur) {
			break
		}
	}
}

func (f *recordEC2) CreateTags(ctx context.Context, p *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	f.noteStart()
	defer atomic.AddInt32(&f.inFlight, -1)

	f.mu.Lock()
	for _, r := range p.Resources {
		f.calls = append(f.calls, r)
	}
	f.mu.Unlock()

	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range p.Resources {
		if err, ok := f.failFor[r]; ok {
			return nil, err
		}
	}
	return &ec2.CreateTagsOutput{}, nil
}

func (f *recordEC2) DescribeInstances(_ context.Context, p *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	out := &ec2.DescribeInstancesOutput{}
	for _, id := range p.InstanceIds {
		out.Reservations = append(out.Reservations, ec2types.Reservation{
			Instances: []ec2types.Instance{{
				InstanceId: aws.String(id),
				State:      &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
			}},
		})
	}
	return out, nil
}

func (f *recordEC2) DescribeVolumes(_ context.Context, _ *ec2.DescribeVolumesInput, _ ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	return &ec2.DescribeVolumesOutput{}, nil
}

func (f *recordEC2) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type recordRDS struct {
	mu    sync.Mutex
	calls []string
}

func (f *recordRDS) AddTagsToResource(_ context.Context, p *rds.AddTagsToResourceInput, _ ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, *p.ResourceName)
	return &rds.AddTagsToResourceOutput{}, nil
}

func (f *recordRDS) DescribeDBInstances(_ context.Context, p *rds.DescribeDBInstancesInput, _ ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error) {
	return &rds.DescribeDBInstancesOutput{
		DBInstances: []rdstypes.DBInstance{{
			DBInstanceIdentifier: p.DBInstanceIdentifier,
			DBInstanceArn:        aws.String("arn:aws:rds:us-east-1:111111111111:db:" + *p.DBInstanceIdentifier),
		}},
	}, nil
}

// --- helpers ---

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(data)
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func testPolicy() tags.Policy {
	return tags.Policy{
		Environments: tags.EnvironmentMap{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		ManagedByValue: "platform-team",
		SkipASGManaged: true,
	}
}

func msg(id, body string) SQSMessage {
	return SQSMessage{MessageID: id, Body: body, ReceiptHandle: "rh-" + id}
}

func newTestOrchestrator(fe *recordEC2, fr *recordRDS, dryRun bool) *Orchestrator {
	return New(Config{
		Policy: testPolicy(),
		Remediator: &remediate.Remediator{
			EC2:    fe,
			RDS:    fr,
			DryRun: dryRun,
		},
		Logger: quietLogger(),
	})
}

// runInstancesBody builds a RunInstances event body with the given instances.
func runInstancesBody(t *testing.T, eventID string, account string, instanceIDs ...string) string {
	t.Helper()
	items := make([]map[string]string, 0, len(instanceIDs))
	for _, id := range instanceIDs {
		items = append(items, map[string]string{"instanceId": id, "reservationId": "r-1"})
	}
	body := map[string]any{
		"eventID":     eventID,
		"eventName":   "RunInstances",
		"eventSource": "ec2.amazonaws.com",
		"awsRegion":   "us-east-1",
		"userIdentity": map[string]any{
			"type":      "AssumedRole",
			"accountId": account,
			"arn":       "arn:aws:sts::" + account + ":assumed-role/DeployRole/sess",
			"sessionContext": map[string]any{
				"sessionIssuer": map[string]any{
					"type": "Role",
					"arn":  "arn:aws:iam::" + account + ":role/DeployRole",
				},
			},
		},
		"requestParameters": map[string]any{},
		"responseElements": map[string]any{
			"instancesSet": map[string]any{"items": items},
		},
	}
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(out)
}

// --- tests ---

func TestProcessBatch_RunInstancesMultipleInstancesTagged(t *testing.T) {
	fe := &recordEC2{}
	o := newTestOrchestrator(fe, &recordRDS{}, false)
	body := runInstancesBody(t, "evt-1", "111111111111", "i-aaa", "i-bbb")

	report := o.ProcessBatch(context.Background(), []SQSMessage{msg("m1", body)})

	if len(report.ToBatchItemFailures()) != 0 {
		t.Errorf("expected no batch failures, got %v", report.ToBatchItemFailures())
	}
	if fe.callCount() != 2 {
		t.Errorf("expected 2 CreateTags calls (one per instance), got %d", fe.callCount())
	}
}

func TestProcessBatch_DuplicateDeliveryIsIdempotent(t *testing.T) {
	fe := &recordEC2{}
	o := newTestOrchestrator(fe, &recordRDS{}, false)
	body := runInstancesBody(t, "evt-dup", "111111111111", "i-aaa", "i-bbb")

	// Simulate at-least-once SQS delivery: same event delivered 3x concurrently.
	var wg sync.WaitGroup
	reports := make([]Report, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			reports[idx] = o.ProcessBatch(context.Background(),
				[]SQSMessage{msg(fmt.Sprintf("dup-%d", idx), body)})
		}(i)
	}
	wg.Wait()

	for i, r := range reports {
		if len(r.ToBatchItemFailures()) != 0 {
			t.Errorf("report %d: unexpected failures %v", i, r.ToBatchItemFailures())
		}
	}
	// Only the first delivery should tag; duplicates are skipped.
	if fe.callCount() != 2 {
		t.Errorf("duplicate delivery caused extra writes: %d CreateTags calls", fe.callCount())
	}
}

func TestProcessBatch_MixedSuccessAndFailure(t *testing.T) {
	fe := &recordEC2{
		failFor: map[string]error{
			"i-bad": &smithy.GenericAPIError{
				Code:    "RequestLimitExceeded",
				Message: "throttled",
			},
		},
	}
	o := newTestOrchestrator(fe, &recordRDS{}, false)

	// Two separate messages so partial-batch failure attribution is clean.
	msgA := msg("mA", runInstancesBody(t, "evt-a", "111111111111", "i-good"))
	msgB := msg("mB", runInstancesBody(t, "evt-b", "111111111111", "i-bad"))

	report := o.ProcessBatch(context.Background(), []SQSMessage{msgA, msgB})
	fails := report.ToBatchItemFailures()

	if len(fails) != 1 {
		t.Fatalf("expected exactly 1 batch item failure, got %d: %+v", len(fails), fails)
	}
	if fails[0].ItemIdentifier != "mB" {
		t.Errorf("expected failure on mB, got %s", fails[0].ItemIdentifier)
	}
	for _, oc := range report.Outcomes {
		if oc.MessageID == "mA" && oc.Retry {
			t.Error("successful message marked retryable")
		}
		if oc.MessageID == "mB" && !oc.Retry {
			t.Error("failed message not marked retryable")
		}
	}
}

func TestProcessBatch_MissingResourceAcknowledged(t *testing.T) {
	// silentEC2 describe returns nothing -> resource missing.
	o := New(Config{
		Policy:     testPolicy(),
		Remediator: &remediate.Remediator{EC2: silentEC2{}, RDS: &recordRDS{}},
		Logger:     quietLogger(),
	})
	body := runInstancesBody(t, "evt-gone", "111111111111", "i-deleted")
	report := o.ProcessBatch(context.Background(), []SQSMessage{msg("m1", body)})
	if len(report.ToBatchItemFailures()) != 0 {
		t.Errorf("missing resource should be acked, got failures %v", report.ToBatchItemFailures())
	}
}

type silentEC2 struct{}

func (silentEC2) CreateTags(context.Context, *ec2.CreateTagsInput, ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	return &ec2.CreateTagsOutput{}, nil
}
func (silentEC2) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	return &ec2.DescribeInstancesOutput{}, nil // no reservations: resource missing
}
func (silentEC2) DescribeVolumes(context.Context, *ec2.DescribeVolumesInput, ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	return &ec2.DescribeVolumesOutput{}, nil
}

func TestProcessBatch_MalformedMessageAcknowledgedNotRetried(t *testing.T) {
	o := newTestOrchestrator(&recordEC2{}, &recordRDS{}, true)
	report := o.ProcessBatch(context.Background(), []SQSMessage{
		msg("bad", `{"not": "valid json"`),
		msg("empty", ""),
	})
	if len(report.ToBatchItemFailures()) != 0 {
		t.Errorf("malformed messages must not be retried: %v", report.ToBatchItemFailures())
	}
}

func TestProcessBatch_ASGInstanceSkipped(t *testing.T) {
	fe := &recordEC2{}
	o := newTestOrchestrator(fe, &recordRDS{}, false)
	body := loadFixture(t, "runinstances-asg.json")
	report := o.ProcessBatch(context.Background(), []SQSMessage{msg("m1", body)})
	if fe.callCount() != 0 {
		t.Errorf("ASG-managed instance must not be tagged, got %d calls", fe.callCount())
	}
	if len(report.ToBatchItemFailures()) != 0 {
		t.Errorf("ASG skip should not fail: %v", report.ToBatchItemFailures())
	}
	skipped := 0
	for _, oc := range report.Outcomes {
		for _, f := range oc.Findings {
			if f.Severity == tags.SeveritySkipped {
				skipped++
			}
		}
	}
	if skipped == 0 {
		t.Error("expected a skipped finding for ASG instance")
	}
}

func TestProcessBatch_ConcurrencyBoundedToFive(t *testing.T) {
	fe := &recordEC2{delay: 30 * time.Millisecond}
	o := newTestOrchestrator(fe, &recordRDS{}, false)

	var msgs []SQSMessage
	for i := 0; i < 10; i++ {
		body := runInstancesBody(t, fmt.Sprintf("evt-c%d", i), "111111111111", fmt.Sprintf("i-c%02d", i))
		msgs = append(msgs, msg(fmt.Sprintf("m%d", i), body))
	}
	o.ProcessBatch(context.Background(), msgs)

	if fe.maxInFlight > 5 {
		t.Errorf("concurrency exceeded bound: max in-flight = %d", fe.maxInFlight)
	}
	if fe.maxInFlight == 0 {
		t.Error("no work observed")
	}
}

func TestProcessBatch_CancellationMarksRemainingRetryable(t *testing.T) {
	fe := &recordEC2{delay: 50 * time.Millisecond}
	o := newTestOrchestrator(fe, &recordRDS{}, false)

	var msgs []SQSMessage
	for i := 0; i < 12; i++ {
		body := runInstancesBody(t, fmt.Sprintf("evt-x%d", i), "111111111111", fmt.Sprintf("i-x%02d", i))
		msgs = append(msgs, msg(fmt.Sprintf("m%d", i), body))
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	report := o.ProcessBatch(ctx, msgs)

	retry := 0
	for _, oc := range report.Outcomes {
		if oc.Retry {
			retry++
		}
	}
	if retry == 0 {
		t.Error("expected cancellation to mark remaining messages retryable")
	}
	if len(report.Outcomes) != len(msgs) {
		t.Errorf("expected outcome per message: %d vs %d", len(report.Outcomes), len(msgs))
	}
}

func TestProcessBatch_UnsupportedEventIgnored(t *testing.T) {
	fe := &recordEC2{}
	o := newTestOrchestrator(fe, &recordRDS{}, false)
	body := `{"eventName":"TerminateInstances","eventSource":"ec2.amazonaws.com","eventID":"x","userIdentity":{"accountId":"111111111111"},"responseElements":{}}`
	report := o.ProcessBatch(context.Background(), []SQSMessage{msg("m1", body)})
	if len(report.ToBatchItemFailures()) != 0 || fe.callCount() != 0 {
		t.Error("unsupported events must be silently acked")
	}
}

func TestProcessBatch_FixturesParseEndToEnd(t *testing.T) {
	// All shipped fixtures must parse and produce no batch failures in dry-run.
	o := newTestOrchestrator(&recordEC2{}, &recordRDS{}, true)
	for _, fx := range []string{
		"runinstances-multi.json", "createvolume.json",
		"createdbinstance.json", "runinstances-asg.json",
	} {
		report := o.ProcessBatch(context.Background(),
			[]SQSMessage{msg("fx-"+fx, loadFixture(t, fx))})
		if len(report.ToBatchItemFailures()) != 0 {
			t.Errorf("fixture %s produced failures: %v", fx, report.ToBatchItemFailures())
		}
	}
}

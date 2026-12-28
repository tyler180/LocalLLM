package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance/internal/config"
)

// codedError mimics an SDK v2 API error with an ErrorCode.
type codedError struct{ code, msg string }

func (e codedError) Error() string     { return e.msg + ": " + e.code }
func (e codedError) ErrorCode() string { return e.code }

type fakeEC2 struct {
	mu           sync.Mutex
	tags         map[string]map[string]string // "type|id" -> tags
	getErrs      []error                      // consumed in order
	createErrs   []error
	getCalls     int
	createCalls  int
	cur, maxConc int64
	delay        time.Duration
}

func (f *fakeEC2) GetTags(ctx context.Context, resourceType, id string) (map[string]string, error) {
	cur := atomic.AddInt64(&f.cur, 1)
	for {
		old := atomic.LoadInt64(&f.maxConc)
		if cur <= old || atomic.CompareAndSwapInt64(&f.maxConc, old, cur) {
			break
		}
	}
	defer atomic.AddInt64(&f.cur, -1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if len(f.getErrs) > 0 {
		err := f.getErrs[0]
		f.getErrs = f.getErrs[1:]
		return nil, err
	}
	out := map[string]string{}
	for k, v := range f.tags[resourceType+"|"+id] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeEC2) CreateTags(ctx context.Context, resourceType string, ids []string, diff map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if len(f.createErrs) > 0 {
		err := f.createErrs[0]
		f.createErrs = f.createErrs[1:]
		return err
	}
	for _, id := range ids {
		k := resourceType + "|" + id
		if f.tags[k] == nil {
			f.tags[k] = map[string]string{}
		}
		for kk, vv := range diff {
			f.tags[k][kk] = vv
		}
	}
	return nil
}

type fakeRDS struct {
	mu            sync.Mutex
	arn           string
	tags          map[string]string
	describeErrs  []error
	tagErrs       []error
	describeCalls int
	tagCalls      int
	lastDiff      map[string]string
}

func (f *fakeRDS) Describe(ctx context.Context, identifier string) (string, map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.describeCalls++
	if len(f.describeErrs) > 0 {
		err := f.describeErrs[0]
		f.describeErrs = f.describeErrs[1:]
		return "", nil, err
	}
	out := map[string]string{}
	for k, v := range f.tags {
		out[k] = v
	}
	return f.arn, out, nil
}

func (f *fakeRDS) TagResource(ctx context.Context, arn string, diff map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagCalls++
	f.lastDiff = diff
	if len(f.tagErrs) > 0 {
		err := f.tagErrs[0]
		f.tagErrs = f.tagErrs[1:]
		return err
	}
	for k, v := range diff {
		f.tags[k] = v
	}
	return nil
}

type fakeAccountClients struct {
	ec2 *fakeEC2
	rds *fakeRDS
}

func (f fakeAccountClients) EC2() EC2Client { return f.ec2 }
func (f fakeAccountClients) RDS() RDSClient { return f.rds }

type fakeFactory struct {
	clients fakeAccountClients
	calls   atomic.Int64
}

func (f *fakeFactory) ClientsFor(ctx context.Context, accountID, region string) (AccountClients, error) {
	f.calls.Add(1)
	return f.clients, nil
}

func testConfig(dryRun bool, concurrency int) config.Config {
	return config.Config{
		DryRun:                    dryRun,
		AccountEnv:                map[string]string{"111122223333": "dev", "222233334444": "qa", "333344445555": "prod"},
		RoleARN:                   map[string]string{},
		RoleName:                  "TagComplianceRole",
		ManagedBy:                 "tag-compliance",
		MaxConcurrency:            concurrency,
		MaxAttempts:               4,
		RetryBaseDelayMS:          1,
		AssumeRoleDurationSeconds: 3600,
	}
}

func newTestProcessor(cfg config.Config, f *fakeFactory) *Processor {
	return New(cfg, f,
		WithSleep(func(ctx context.Context, d time.Duration) error { return nil }),
		WithRand(func() float64 { return 0.5 }),
		WithLogger(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))),
	)
}

// envelope builds an EventBridge envelope around a CloudTrail detail.
func envelope(source, eventName, account, region, eventID string, request, response map[string]any) string {
	detail := map[string]any{
		"eventSource":        source,
		"eventName":          eventName,
		"awsRegion":          region,
		"recipientAccountId": account,
		"eventID":            eventID,
		"requestParameters":  request,
		"responseElements":   response,
		"userIdentity": map[string]any{
			"type":        "AssumedRole",
			"principalId": "DeployRole:session-1",
			"arn":         "arn:aws:sts::" + account + ":assumed-role/DeployRole/session-1",
			"accountId":   account,
		},
	}
	body, _ := json.Marshal(map[string]any{
		"version": "1", "id": "env-" + eventID, "detail-type": "AWS API Call via CloudTrail",
		"source": "aws." + source[:len(source)-14], "account": account, "detail": detail,
	})
	return string(body)
}

func runInstancesBody(account, region, eventID string, instanceIDs ...string) string {
	items := []map[string]any{}
	for _, id := range instanceIDs {
		items = append(items, map[string]any{"instanceId": id})
	}
	return envelope("ec2.amazonaws.com", "RunInstances", account, region, eventID,
		map[string]any{"dryRun": false},
		map[string]any{"instancesSet": map[string]any{"items": items}})
}

func TestDryRunWritesNothing(t *testing.T) {
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(true, 5), f)
	failures, err := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-1")}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	if f.clients.ec2.createCalls != 0 {
		t.Fatalf("dry-run must not call CreateTags, got %d", f.clients.ec2.createCalls)
	}
}

func TestWriteModeTagsMissingWithDerivedCreatedBy(t *testing.T) {
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, err := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-1")}})
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	got := f.clients.ec2.tags["instance|i-1"]
	if got["environment"] != "dev" || got["managedby"] != "tag-compliance" ||
		got["createdby"] != "arn:aws:sts::111122223333:assumed-role/DeployRole/session-1" {
		t.Fatalf("unexpected tags: %v", got)
	}
}

func TestMultiInstanceAllTagged(t *testing.T) {
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("222233334444", "us-east-1", "e1", "i-a", "i-b", "i-c")}})
	if len(failures) != 0 {
		t.Fatalf("failures=%v", failures)
	}
	for _, id := range []string{"i-a", "i-b", "i-c"} {
		if f.clients.ec2.tags["instance|"+id]["environment"] != "qa" {
			t.Fatalf("%s missing qa environment: %v", id, f.clients.ec2.tags["instance|"+id])
		}
	}
}

func TestPreserveExistingAndEnvironmentConflictIsNoWrite(t *testing.T) {
	ec2 := &fakeEC2{tags: map[string]map[string]string{
		"instance|i-1": {"environment": "prod", "managedby": "custom", "createdby": "someone"},
	}}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-1")}})
	if len(failures) != 0 {
		t.Fatalf("conflict must not fail the record: %v", failures)
	}
	if ec2.createCalls != 0 {
		t.Fatalf("all required tags present: no write expected, got %d", ec2.createCalls)
	}
	if ec2.tags["instance|i-1"]["environment"] != "prod" {
		t.Fatal("existing environment must be preserved on conflict")
	}
}

func TestASGInstanceSkipped(t *testing.T) {
	items := []map[string]any{{"instanceId": "i-asg", "tags": []map[string]string{{"key": "aws:autoscaling:groupName", "value": "web-asg"}}}}
	body := envelope("ec2.amazonaws.com", "RunInstances", "111122223333", "us-west-2", "e-asg",
		map[string]any{"dryRun": false},
		map[string]any{"instancesSet": map[string]any{"items": items}})
	ec2 := &fakeEC2{tags: map[string]map[string]string{}}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if len(failures) != 0 {
		t.Fatalf("ASG skip must succeed: %v", failures)
	}
	if ec2.getCalls != 0 || ec2.createCalls != 0 {
		t.Fatalf("ASG instance must not be read or tagged: get=%d create=%d", ec2.getCalls, ec2.createCalls)
	}
}

func TestCreateVolumeTagged(t *testing.T) {
	ec2 := &fakeEC2{tags: map[string]map[string]string{}}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	body := envelope("ec2.amazonaws.com", "CreateVolume", "333344445555", "eu-west-1", "e-vol",
		map[string]any{"availabilityZone": "eu-west-1a"},
		map[string]any{"volumeId": "vol-1"})
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if len(failures) != 0 {
		t.Fatalf("failures=%v", failures)
	}
	if got := ec2.tags["volume|vol-1"]; got["environment"] != "prod" {
		t.Fatalf("volume tags = %v", got)
	}
}

func TestRDSDescribeThenTag(t *testing.T) {
	rds := &fakeRDS{arn: "arn:aws:rds:us-east-1:222233334444:db:orders-db", tags: map[string]string{}}
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: rds}}
	p := newTestProcessor(testConfig(false, 5), f)
	body := envelope("rds.amazonaws.com", "CreateDBInstance", "222233334444", "us-east-1", "e-rds",
		map[string]any{"DBInstanceIdentifier": "orders-db"},
		map[string]any{"dBInstanceIdentifier": "orders-db"})
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if len(failures) != 0 {
		t.Fatalf("failures=%v", failures)
	}
	if rds.describeCalls != 1 || rds.tagCalls != 1 {
		t.Fatalf("describe=%d tag=%d, want 1/1", rds.describeCalls, rds.tagCalls)
	}
	if rds.lastDiff["environment"] != "qa" {
		t.Fatalf("lastDiff = %v", rds.lastDiff)
	}
}

func TestConcurrentDuplicateDeliveryProcessedOnce(t *testing.T) {
	ec2 := &fakeEC2{tags: map[string]map[string]string{}}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	body := runInstancesBody("111122223333", "us-west-2", "dup-event", "i-dup")
	failures, err := p.ProcessBatch(context.Background(), []Record{
		{MessageID: "m1", Body: body},
		{MessageID: "m2", Body: body},
		{MessageID: "m3", Body: body},
	})
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	if ec2.createCalls != 1 {
		t.Fatalf("duplicate event IDs in one batch must write once, got %d writes", ec2.createCalls)
	}
	// Redelivery in a later invocation is a no-op: tags already present.
	failures, _ = p.ProcessBatch(context.Background(), []Record{{MessageID: "m4", Body: body}})
	if len(failures) != 0 || ec2.createCalls != 1 {
		t.Fatalf("redelivery must be idempotent: failures=%v writes=%d", failures, ec2.createCalls)
	}
}

func TestMixedBatchOnlyFailedRecordsReported(t *testing.T) {
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{arn: "arn:aws:rds:us-east-1:222233334444:db:orders-db", tags: map[string]string{}}}}
	p := newTestProcessor(testConfig(false, 5), f)
	rdsBody := envelope("rds.amazonaws.com", "CreateDBInstance", "222233334444", "us-east-1", "e-rds",
		map[string]any{"DBInstanceIdentifier": "orders-db"},
		map[string]any{"dBInstanceIdentifier": "orders-db"})
	failures, err := p.ProcessBatch(context.Background(), []Record{
		{MessageID: "good-ec2", Body: runInstancesBody("111122223333", "us-west-2", "e-good", "i-good")},
		{MessageID: "bad-json", Body: "{not json"},
		{MessageID: "good-rds", Body: rdsBody},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].ItemIdentifier != "bad-json" {
		t.Fatalf("want only bad-json failed, got %v", failures)
	}
	if f.clients.rds.tagCalls != 1 {
		t.Fatal("good RDS record must still be processed despite a bad sibling")
	}
}

func TestMissingResourceRetriesThenFails(t *testing.T) {
	ec2 := &fakeEC2{
		tags: map[string]map[string]string{},
		getErrs: []error{
			codedError{"InvalidInstanceID.NotFound", "gone"},
			codedError{"InvalidInstanceID.NotFound", "gone"},
			codedError{"InvalidInstanceID.NotFound", "gone"},
			codedError{"InvalidInstanceID.NotFound", "gone"},
		},
	}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-missing")}})
	if len(failures) != 1 || failures[0].ItemIdentifier != "m1" {
		t.Fatalf("missing resource must fail the record: %v", failures)
	}
	if ec2.getCalls != 4 {
		t.Fatalf("NotFound is retryable: want 4 GetTags attempts (MaxAttempts), got %d", ec2.getCalls)
	}
}

func TestThrottlingRetriesThenSucceeds(t *testing.T) {
	ec2 := &fakeEC2{
		tags: map[string]map[string]string{},
		getErrs: []error{
			codedError{"Throttling", "slow down"},
			codedError{"Throttling", "slow down"},
		},
	}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-1")}})
	if len(failures) != 0 {
		t.Fatalf("throttling must be retried to success: %v", failures)
	}
	if ec2.getCalls != 3 {
		t.Fatalf("want 3 GetTags attempts, got %d", ec2.getCalls)
	}
}

func TestNonRetryableErrorDoesNotRetry(t *testing.T) {
	ec2 := &fakeEC2{
		tags:    map[string]map[string]string{},
		getErrs: []error{codedError{"AccessDenied", "denied"}},
	}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-1")}})
	if len(failures) != 1 || ec2.getCalls != 1 {
		t.Fatalf("AccessDenied must fail without retry: failures=%v calls=%d", failures, ec2.getCalls)
	}
}

func TestUnallowlistedAccountFails(t *testing.T) {
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: runInstancesBody("999988887777", "us-west-2", "e1", "i-1")}})
	if len(failures) != 1 {
		t.Fatalf("unallowlisted account must fail: %v", failures)
	}
	if f.calls.Load() != 0 {
		t.Fatal("no role assumption must happen for unallowlisted accounts")
	}
}

func TestDryRunCloudTrailEventSkipped(t *testing.T) {
	body := envelope("ec2.amazonaws.com", "RunInstances", "111122223333", "us-west-2", "e-dry",
		map[string]any{"dryRun": true},
		map[string]any{"instancesSet": map[string]any{"items": []map[string]any{{"instanceId": "i-x"}}}})
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if len(failures) != 0 || f.calls.Load() != 0 {
		t.Fatalf("dryRun CloudTrail events must be skipped without any AWS call: failures=%v factoryCalls=%d", failures, f.calls.Load())
	}
}

func TestUnsupportedEventFails(t *testing.T) {
	body := envelope("ec2.amazonaws.com", "StopInstances", "111122223333", "us-west-2", "e-stop",
		map[string]any{}, map[string]any{})
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	failures, _ := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if len(failures) != 1 {
		t.Fatalf("unsupported event must fail: %v", failures)
	}
}

func TestConcurrencyBoundedAtFive(t *testing.T) {
	ec2 := &fakeEC2{tags: map[string]map[string]string{}, delay: 15 * time.Millisecond}
	f := &fakeFactory{clients: fakeAccountClients{ec2: ec2, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	records := make([]Record, 0, 20)
	for i := 0; i < 20; i++ {
		records = append(records, Record{
			MessageID: fmt.Sprintf("m%d", i),
			Body:      runInstancesBody("111122223333", "us-west-2", fmt.Sprintf("e-%d", i), fmt.Sprintf("i-%d", i)),
		})
	}
	failures, err := p.ProcessBatch(context.Background(), records)
	if err != nil || len(failures) != 0 {
		t.Fatalf("failures=%v err=%v", failures, err)
	}
	if maxConc := atomic.LoadInt64(&ec2.maxConc); maxConc > 5 {
		t.Fatalf("concurrency bound violated: max in flight %d > 5", maxConc)
	} else if maxConc < 2 {
		t.Fatalf("expected real parallelism, max in flight = %d", maxConc)
	}
}

func TestCancelledContextReturnsBatchError(t *testing.T) {
	f := &fakeFactory{clients: fakeAccountClients{ec2: &fakeEC2{tags: map[string]map[string]string{}}, rds: &fakeRDS{}}}
	p := newTestProcessor(testConfig(false, 5), f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.ProcessBatch(ctx, []Record{{MessageID: "m1", Body: runInstancesBody("111122223333", "us-west-2", "e1", "i-1")}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context must return an error, got %v", err)
	}
}

func TestIsRetryableClassification(t *testing.T) {
	if !IsRetryable(codedError{"Throttling", "x"}) || !IsRetryable(codedError{"InvalidVolume.NotFound", "x"}) {
		t.Fatal("throttling and NotFound must be retryable")
	}
	if IsRetryable(codedError{"AccessDenied", "x"}) || IsRetryable(context.Canceled) {
		t.Fatal("AccessDenied and cancellation must not be retryable")
	}
}

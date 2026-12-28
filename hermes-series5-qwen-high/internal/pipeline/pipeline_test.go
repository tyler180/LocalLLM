package pipeline

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/remediation"
	"github.com/example/tag-compliance-pipeline/internal/tags"
)

// ---------- fakes ----------

type fakeTagger struct {
	mu         sync.Mutex
	tags       map[string][]tags.Tag // key: resource ID
	applyLog   map[string][]tags.Tag // resource ID -> applied tags
	getErr     map[string]error
	applyErr   map[string]error
	applyCalls int
	getCalls   int
	blockCh    chan struct{} // if non-nil, GetTags waits on it
}

func newFakeTagger() *fakeTagger {
	return &fakeTagger{
		tags:     map[string][]tags.Tag{},
		applyLog: map[string][]tags.Tag{},
		getErr:   map[string]error{},
		applyErr: map[string]error{},
	}
}

func (f *fakeTagger) GetTags(ctx context.Context, ref remediation.ResourceRef) ([]tags.Tag, error) {
	f.mu.Lock()
	f.getCalls++
	f.mu.Unlock()
	if f.blockCh != nil {
		<-f.blockCh
		// Respect cancellation like a real API call would.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.getErr[ref.ID]; ok {
		return nil, err
	}
	return f.tags[ref.ID], nil
}

func (f *fakeTagger) ApplyTags(_ context.Context, ref remediation.ResourceRef, add []tags.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyCalls++
	if err, ok := f.applyErr[ref.ID]; ok {
		return err
	}
	f.applyLog[ref.ID] = append(f.applyLog[ref.ID], add...)
	for _, tg := range add {
		f.tags[ref.ID] = append(f.tags[ref.ID], tg)
	}
	return nil
}

func (f *fakeTagger) appliedCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.applyLog[id])
}

func (f *fakeTagger) totalApplyCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applyCalls
}

type fakeProvider struct {
	mu       sync.Mutex
	byAcct   map[string]remediation.Tagger
	fallback remediation.Tagger
	err      error // if set, Tag() fails for every account
}

func (p *fakeProvider) Tag(_ context.Context, account, _ string) (remediation.Tagger, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	if t, ok := p.byAcct[account]; ok {
		return t, nil
	}
	return p.fallback, nil
}

// ---------- helpers ----------

func testConfig(t *testing.T, dryRun bool) *config.Config {
	t.Helper()
	dr := dryRun
	cfg, err := config.Load([]byte(fmt.Sprintf(`{
		"pipeline_account": "444444444444",
		"dry_run": %v,
		"default_managedby": "platform-team",
		"required_tags": ["managedby", "createdby", "environment"],
		"concurrency": 5,
		"environments": {
			"dev": ["111111111111"],
			"qa": ["222222222222"],
			"prod": ["333333333333"]
		},
		"cross_account_roles": {
			"222222222222": "arn:aws:iam::222222222222:role/OrgAccessRole",
			"333333333333": "arn:aws:iam::333333333333:role/OrgAccessRole"
		}
	}`, dr)))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func newTestLogger() (*slog.Logger, *strings.Builder, *sync.Mutex) {
	var sb strings.Builder
	var mu sync.Mutex
	l := slog.New(slog.NewJSONHandler(&lockedWriter{&sb, &mu}, nil))
	return l, &sb, &mu
}

type lockedWriter struct {
	sb *strings.Builder
	mu *sync.Mutex
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.Write(p)
}

func runInstancesBody(account, region string, ids ...string) string {
	items := make([]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, fmt.Sprintf(`{"instanceId":%q}`, id))
	}
	return fmt.Sprintf(`{
		"id": "evt-%s",
		"detail-type": "AWS API Call via CloudTrail",
		"source": "aws.ec2",
		"account": %q,
		"region": %q,
		"detail": {
			"eventID": "ct-%s",
			"eventName": "RunInstances",
			"eventSource": "ec2.amazonaws.com",
			"awsRegion": %q,
			"userIdentity": {
				"type": "AssumedRole",
				"arn": "arn:aws:sts::%s:assumed-role/TerraformLaunch/ec2-api",
				"accountId": %q
			},
			"responseElements": {"instancesSet": {"items": [%s]}}
		}
	}`, strings.Join(ids, "-"), account, region, strings.Join(ids, "-"), region, account, account, strings.Join(items, ","))
}

func createVolumeBody(account, region, volID string) string {
	return fmt.Sprintf(`{
		"id": "evt-vol-%s",
		"detail-type": "AWS API Call via CloudTrail",
		"source": "aws.ec2",
		"account": %q,
		"region": %q,
		"detail": {
			"eventName": "CreateVolume",
			"eventSource": "ec2.amazonaws.com",
			"awsRegion": %q,
			"userIdentity": {"type": "IAMUser", "arn": "arn:aws:iam::%s:user/ci", "accountId": %q},
			"responseElements": {"volumeId": %q}
		}
	}`, volID, account, region, region, account, account, volID)
}

func sqsMsg(id, body string) events.SQSMessage {
	return events.SQSMessage{MessageId: id, Body: body}
}

func failedIDs(resp events.SQSEventResponse) []string {
	out := make([]string, 0, len(resp.BatchItemFailures))
	for _, f := range resp.BatchItemFailures {
		out = append(out, f.ItemIdentifier)
	}
	return out
}

// ---------- tests ----------

func TestApplyTagsEndToEnd(t *testing.T) {
	ft := newFakeTagger()
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})

	body := runInstancesBody("111111111111", "us-east-1", "i-aaa", "i-bbb")
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", body)},
	})
	if err != nil {
		t.Fatalf("HandleSQSEvent: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", failedIDs(resp))
	}
	for _, id := range []string{"i-aaa", "i-bbb"} {
		applied := map[string]string{}
		for _, tg := range ft.applyLog[id] { // read via lock in real code path
			applied[tg.Key] = tg.Value
		}
		if applied["managedby"] != "platform-team" {
			t.Errorf("%s: managedby not applied: %v", id, ft.applyLog[id])
		}
		if applied["createdby"] != "arn:aws:sts::111111111111:assumed-role/TerraformLaunch/ec2-api" {
			t.Errorf("%s: createdby not derived from assumed role: %v", id, applied)
		}
		if applied["environment"] != "dev" {
			t.Errorf("%s: environment not derived from account mapping: %v", id, applied)
		}
	}
}

func TestDryRunIsDefaultAndAppliesNothing(t *testing.T) {
	ft := newFakeTagger()
	// Load with no dry_run field at all: default must be true.
	cfg, err := config.Load([]byte(`{"environments":{"dev":["111111111111"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsDryRun() {
		t.Fatal("dry-run must default to true")
	}
	proc := New(cfg, testLogger(), &fakeProvider{fallback: ft})
	resp, _ := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", runInstancesBody("111111111111", "us-east-1", "i-aaa"))},
	})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("dry run should succeed: %v", failedIDs(resp))
	}
	if ft.totalApplyCalls() != 0 {
		t.Fatalf("dry run must not call ApplyTags, got %d calls", ft.totalApplyCalls())
	}
}

func TestMixedBatchPartialFailure(t *testing.T) {
	ft := newFakeTagger()
	ft.applyErr["vol-bad"] = fmt.Errorf("%w: ThrottlingException", remediation.ErrThrottled)
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})

	good := sqsMsg("m-good", runInstancesBody("111111111111", "us-east-1", "i-good"))
	bad := sqsMsg("m-bad", createVolumeBody("111111111111", "us-east-1", "vol-bad"))
	malformed := sqsMsg("m-malformed", `{not json`)

	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{good, bad, malformed},
	})
	if err != nil {
		t.Fatalf("HandleSQSEvent: %v", err)
	}
	failures := failedIDs(resp)
	if len(failures) != 1 || failures[0] != "m-bad" {
		t.Fatalf("expected only m-bad to fail, got %v", failures)
	}
	if ft.appliedCount("i-good") == 0 {
		t.Error("good message should have been tagged")
	}
}

func TestConcurrentDuplicateDeliveryWithinBatch(t *testing.T) {
	ft := newFakeTagger()
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})

	// The same creation event delivered twice in one batch (SQS at-least-once).
	body := runInstancesBody("111111111111", "us-east-1", "i-dup")
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m-dup-1", body), sqsMsg("m-dup-2", body)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", failedIDs(resp))
	}
	if got := ft.appliedCount("i-dup"); got != 3 {
		// 3 tag keys applied exactly once each via singleflight dedupe.
		t.Errorf("expected each required tag applied once (3 total), got %d apply operations", got)
	}
	if ft.totalApplyCalls() != 1 {
		t.Errorf("expected exactly 1 ApplyTags call for duplicate delivery, got %d", ft.totalApplyCalls())
	}
}

func TestConcurrentDuplicateDeliveryAcrossBatches(t *testing.T) {
	ft := newFakeTagger()
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})

	body := runInstancesBody("111111111111", "us-east-1", "i-conc")
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
				Records: []events.SQSMessage{sqsMsg(fmt.Sprintf("m-%d", i), body)},
			})
			if err != nil {
				errs[i] = err
				return
			}
			if len(resp.BatchItemFailures) != 0 {
				errs[i] = fmt.Errorf("unexpected failures: %v", failedIDs(resp))
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: %v", i, err)
		}
	}
	// Final state must be compliant regardless of interleaving.
	have := map[string]string{}
	ft.mu.Lock()
	for _, tg := range ft.tags["i-conc"] {
		have[tg.Key] = tg.Value
	}
	ft.mu.Unlock()
	for _, k := range []string{"managedby", "createdby", "environment"} {
		if have[k] == "" {
			t.Errorf("required tag %s missing after concurrent duplicates: %v", k, have)
		}
	}
}

func TestSequentialRedeliveryIsIdempotent(t *testing.T) {
	ft := newFakeTagger()
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})
	body := runInstancesBody("111111111111", "us-east-1", "i-redeliver")

	for i := 0; i < 3; i++ {
		resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
			Records: []events.SQSMessage{sqsMsg(fmt.Sprintf("m-%d", i), body)},
		})
		if err != nil || len(resp.BatchItemFailures) != 0 {
			t.Fatalf("delivery %d: err=%v failures=%v", i, err, failedIDs(resp))
		}
	}
	if ft.totalApplyCalls() != 1 {
		t.Errorf("expected exactly one ApplyTags across redeliveries, got %d", ft.totalApplyCalls())
	}
}

func TestMalformedAndUnsupportedAcknowledged(t *testing.T) {
	ft := newFakeTagger()
	_, logBuf, logMu := newTestLogger()
	proc := New(testConfig(t, false), logBufLogger(logBuf, logMu), &fakeProvider{fallback: ft})

	unsupported := runInstancesBody("111111111111", "us-east-1", "i-x")
	unsupported = strings.Replace(unsupported, `"RunInstances"`, `"DescribeInstances"`, 1)

	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{
			sqsMsg("m-bad-json", `{oops`),
			sqsMsg("m-unsupported", unsupported),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("malformed/unsupported must be ACKed, got failures %v", failedIDs(resp))
	}
	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(out, "not retryable") {
		t.Errorf("expected structured ERROR log for skipped messages, got: %s", out)
	}
}

func TestUnknownAccountAcknowledgedWithoutTagging(t *testing.T) {
	ft := newFakeTagger()
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", runInstancesBody("999999999999", "us-east-1", "i-unknown"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unmapped account must be ACKed, got %v", failedIDs(resp))
	}
	if ft.totalApplyCalls() != 0 {
		t.Error("unmapped account must not be tagged")
	}
}

func TestMissingResourceAcknowledged(t *testing.T) {
	ft := newFakeTagger()
	ft.getErr["vol-gone"] = fmt.Errorf("%w: InvalidVolume.NotFound", remediation.ErrNotFound)
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", createVolumeBody("111111111111", "us-east-1", "vol-gone"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("missing resource must be ACKed (permanent), got %v", failedIDs(resp))
	}
}

func TestThrottlingReturnsBatchFailure(t *testing.T) {
	ft := newFakeTagger()
	ft.getErr["i-throttled"] = fmt.Errorf("%w: ThrottlingException", remediation.ErrThrottled)
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m-throttle", runInstancesBody("111111111111", "us-east-1", "i-throttled"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fails := failedIDs(resp); len(fails) != 1 || fails[0] != "m-throttle" {
		t.Fatalf("throttled message must redrive, got %v", fails)
	}
}

func TestAccessDeniedIsPermanent(t *testing.T) {
	proc := New(testConfig(t, false), testLogger(),
		&fakeProvider{err: fmt.Errorf("%w: no allowlisted role", remediation.ErrAccessDenied)})
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", runInstancesBody("222222222222", "us-east-1", "i-x"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("access denied must not burn redrive attempts, got %v", failedIDs(resp))
	}
}

func TestConflictReportedAndPreserved(t *testing.T) {
	ft := newFakeTagger()
	ft.tags["i-conflict"] = []tags.Tag{{Key: "managedby", Value: "other-team"}}
	_, logBuf, logMu := newTestLogger()
	proc := New(testConfig(t, false), logBufLogger(logBuf, logMu), &fakeProvider{fallback: ft})

	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", runInstancesBody("111111111111", "us-east-1", "i-conflict"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("conflict must not fail the message, got %v", failedIDs(resp))
	}
	if ft.appliedCount("i-conflict") != 0 {
		t.Error("conflicting tag must not be overwritten")
	}
	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(out, "tag conflict") || !strings.Contains(out, "other-team") {
		t.Errorf("expected conflict reported in structured logs, got: %s", out)
	}
}

func TestASGManagedInstanceSkipped(t *testing.T) {
	ft := newFakeTagger()
	ft.tags["i-asg"] = []tags.Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}}
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", runInstancesBody("111111111111", "us-east-1", "i-asg"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("ASG skip must succeed, got %v", failedIDs(resp))
	}
	if ft.totalApplyCalls() != 0 {
		t.Error("ASG-managed instances must not be tagged")
	}
}

func TestExistingValidTagsPreserved(t *testing.T) {
	ft := newFakeTagger()
	ft.tags["i-pres"] = []tags.Tag{{Key: "Name", Value: "keep-me"}, {Key: "team", Value: "data"}}
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})
	resp, _ := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{sqsMsg("m1", runInstancesBody("111111111111", "us-east-1", "i-pres"))},
	})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", failedIDs(resp))
	}
	ft.mu.Lock()
	appliedKeys := map[string]bool{}
	for _, tg := range ft.applyLog["i-pres"] {
		appliedKeys[tg.Key] = true
	}
	ft.mu.Unlock()
	if appliedKeys["Name"] || appliedKeys["team"] {
		t.Errorf("existing tags must be preserved, applied: %v", appliedKeys)
	}
	if !appliedKeys["managedby"] || !appliedKeys["createdby"] || !appliedKeys["environment"] {
		t.Errorf("required tags should still be added: %v", appliedKeys)
	}
}

func TestCancellationFailsUnprocessedMessages(t *testing.T) {
	ft := newFakeTagger()
	ft.blockCh = make(chan struct{}) // GetTags blocks until closed
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{fallback: ft})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan events.SQSEventResponse, 1)
	go func() {
		resp, _ := proc.HandleSQSEvent(ctx, events.SQSEvent{
			Records: []events.SQSMessage{
				sqsMsg("m1", runInstancesBody("111111111111", "us-east-1", "i-1")),
				sqsMsg("m2", runInstancesBody("111111111111", "us-east-1", "i-2")),
			},
		})
		done <- resp
	}()

	// Let a worker pick up m1 and block in GetTags, then cancel.
	time.Sleep(50 * time.Millisecond)
	cancel()
	close(ft.blockCh) // unblock so the in-flight worker finishes with ctx error

	select {
	case resp := <-done:
		fails := failedIDs(resp)
		if len(fails) == 0 {
			t.Fatal("expected failures after cancellation so messages redrive")
		}
		for _, id := range fails {
			if id != "m1" && id != "m2" {
				t.Errorf("unexpected failed id %q", id)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HandleSQSEvent did not return after cancellation")
	}
}

func TestCrossAccountUsesProviderPerAccount(t *testing.T) {
	dev := newFakeTagger()
	qa := newFakeTagger()
	proc := New(testConfig(t, false), testLogger(), &fakeProvider{
		fallback: dev,
		byAcct:   map[string]remediation.Tagger{"222222222222": qa},
	})
	resp, err := proc.HandleSQSEvent(context.Background(), events.SQSEvent{
		Records: []events.SQSMessage{
			sqsMsg("m1", runInstancesBody("111111111111", "us-east-1", "i-dev")),
			sqsMsg("m2", runInstancesBody("222222222222", "eu-west-1", "i-qa")),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures: %v", failedIDs(resp))
	}
	if dev.appliedCount("i-dev") == 0 || qa.appliedCount("i-qa") == 0 {
		t.Error("each account's resources should be tagged via its own client")
	}
	if dev.totalApplyCalls()+qa.totalApplyCalls() != 2 {
		t.Errorf("expected one ApplyTags per account, dev=%d qa=%d", dev.totalApplyCalls(), qa.totalApplyCalls())
	}
}

func logBufLogger(sb *strings.Builder, mu *sync.Mutex) *slog.Logger {
	return slog.New(slog.NewJSONHandler(&lockedWriter{sb, mu}, nil))
}

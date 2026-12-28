package tagger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	smithy "github.com/aws/smithy-go"

	"tagpipeline/internal/policy"
)

// fakeTagger is a configurable ResourceTagger for tests.
type fakeTagger struct {
	mu       sync.Mutex
	calls    map[string][]map[string]string
	inflight int32
	maxSeen  int32
	// behavior per resource id: "ok", "throttle:N", "missing", "error"
	behavior     map[string]string
	throttleErrs int32
	delay        time.Duration
}

func newFake(behavior map[string]string) *fakeTagger {
	return &fakeTagger{calls: map[string][]map[string]string{}, behavior: behavior}
}

func (f *fakeTagger) Kind() string { return "fake" }

func (f *fakeTagger) EnsureTags(ctx context.Context, account, region, id string, tags map[string]string, dryRun bool) error {
	cur := atomic.AddInt32(&f.inflight, 1)
	for {
		max := atomic.LoadInt32(&f.maxSeen)
		if cur <= max || atomic.CompareAndSwapInt32(&f.maxSeen, max, cur) {
			break
		}
	}
	defer atomic.AddInt32(&f.inflight, -1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.calls[id] = append(f.calls[id], tags)
	f.mu.Unlock()
	switch b := f.behavior[id]; b {
	case "missing":
		return fmt.Errorf("%w: %s", ErrMissingResource, id)
	case "error":
		return errors.New("boom")
	default:
		return nil
	}
}

func (f *fakeTagger) callCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls[id])
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testOptions(handlers map[string]ResourceTagger, policyCfg policy.Config) Options {
	return Options{
		Policy:   policyCfg,
		Handlers: handlers,
		Resolver: &AllowlistResolver{
			PipelineAccount: "111122223333",
			Roles:           map[string]string{"222233334444": "arn:aws:iam::222233334444:role/tag-pipeline"},
		},
		MaxConcurrency: 5,
		DryRun:         true,
		Logger:         testLogger(),
		RetryBaseDelay: time.Millisecond,
	}
}

func runInstanceFixture(instanceIDs ...string) string {
	items := ""
	for i, id := range instanceIDs {
		if i > 0 {
			items += ","
		}
		items += fmt.Sprintf(`{"instanceId":%q}`, id)
	}
	return fmt.Sprintf(`{
	  "version":"0","id":"env-1","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2",
	  "detail":{
	    "eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-east-1",
	    "eventID":"ev-1",
	    "userIdentity":{"type":"AssumedRole","accountId":"111122223333",
	      "arn":"arn:aws:sts::111122223333:assumed-role/deployer/sess",
	      "sessionContext":{"sessionIssuer":{"arn":"arn:aws:iam::111122223333:role/deployer","sessionName":"sess"}}},
	    "responseElements":{"instancesSet":{"items":[%s]}}
	  }}`, items)
}

func defaultPolicy() policy.Config {
	return policy.Config{
		AccountEnvironment: map[string]string{
			"111122223333": "prod",
			"222233334444": "dev",
		},
		ManagedBy: "tag-pipeline",
	}
}

func TestProcessAppliesRequiredTags(t *testing.T) {
	f := newFake(map[string]string{})
	tg, err := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	if err != nil {
		t.Fatal(err)
	}
	res := tg.Process(context.Background(), []SQSMessage{{MessageID: "m1", Body: runInstanceFixture("i-1", "i-2")}})
	if len(res.FailedIDs) != 0 {
		t.Fatalf("unexpected failures: %v", res.FailedIDs)
	}
	if f.callCount("i-1") != 1 || f.callCount("i-2") != 1 {
		t.Fatalf("expected each instance tagged once, got %d/%d", f.callCount("i-1"), f.callCount("i-2"))
	}
	f.mu.Lock()
	tags := f.calls["i-1"][0]
	f.mu.Unlock()
	if tags["environment"] != "prod" || tags["createdby"] != "role:deployer" || tags["managedby"] != "tag-pipeline" {
		t.Fatalf("unexpected applied tags: %v", tags)
	}
}

func TestProcessMixedBatchPartialFailure(t *testing.T) {
	f := newFake(map[string]string{"i-bad": "error"})
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	good := SQSMessage{MessageID: "m-good", Body: runInstanceFixture("i-good")}
	bad := SQSMessage{MessageID: "m-bad", Body: runInstanceFixture("i-bad")}
	malformed := SQSMessage{MessageID: "m-malformed", Body: "not-json"}
	res := tg.Process(context.Background(), []SQSMessage{good, bad, malformed})
	if len(res.FailedIDs) != 2 {
		t.Fatalf("expected 2 failures, got %v", res.FailedIDs)
	}
	for _, id := range res.FailedIDs {
		if id != "m-bad" && id != "m-malformed" {
			t.Fatalf("unexpected failure id %q", id)
		}
	}
	if f.callCount("i-good") != 1 {
		t.Fatal("good message should still be processed")
	}
}

func TestProcessMissingResourceIsPermanent(t *testing.T) {
	f := newFake(map[string]string{"i-gone": "missing"})
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	res := tg.Process(context.Background(), []SQSMessage{{MessageID: "m1", Body: runInstanceFixture("i-gone")}})
	// Missing resources are reported as failures (redrive to DLQ) but the
	// error is classified permanent so operators know retrying won't help.
	if len(res.FailedIDs) != 1 {
		t.Fatalf("expected failure reported, got %v", res.FailedIDs)
	}
	var mr MessageResult
	for _, r := range res.Results {
		mr = r
	}
	if mr.Resources[0].Err == nil || !IsPermanent(mr.Resources[0].Err) {
		t.Fatalf("expected permanent error, got %v", mr.Resources[0].Err)
	}
}

func TestProcessSkipsASGManaged(t *testing.T) {
	f := newFake(map[string]string{})
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	body := `{
	  "version":"0","id":"e","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2",
	  "detail":{"eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-east-1",
	    "eventID":"ev","userIdentity":{"accountId":"111122223333","arn":"arn:aws:iam::111122223333:role/x"},
	    "requestParameters":{"instancesSet":{"items":[{"tagSpecifications":[{"tags":[{"Key":"aws:autoscaling:groupName","Value":"asg"}]}]}]}},
	    "responseElements":{"instancesSet":{"items":[{"instanceId":"i-asg"}]}}}}`
	res := tg.Process(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if len(res.FailedIDs) != 0 {
		t.Fatalf("ASG skip should not fail: %v", res.FailedIDs)
	}
	if f.callCount("i-asg") != 0 {
		t.Fatal("ASG-managed instance must not be tagged")
	}
	if len(res.Results[0].Violations) == 0 || res.Results[0].Violations[0].Code != "asg_managed" {
		t.Fatalf("expected asg_managed violation, got %+v", res.Results[0].Violations)
	}
}

func TestProcessUnmappedAccountFails(t *testing.T) {
	f := newFake(map[string]string{})
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	body := runInstanceFixture("i-1")
	// Rewrite account to an unmapped one.
	body = replace(body, "111122223333", "999988887777")
	res := tg.Process(context.Background(), []SQSMessage{{MessageID: "m1", Body: body}})
	if len(res.FailedIDs) != 1 {
		t.Fatalf("expected failure for unmapped account, got %v", res.FailedIDs)
	}
}

func replace(s, old, new string) string {
	out := ""
	for {
		i := indexOf(s, old)
		if i < 0 {
			return out + s
		}
		out += s[:i] + new
		s = s[i+len(old):]
	}
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestProcessConcurrentDuplicateDelivery(t *testing.T) {
	f := newFake(map[string]string{})
	f.delay = 5 * time.Millisecond
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	body := runInstanceFixture("i-dup")
	var msgs []SQSMessage
	for i := 0; i < 10; i++ {
		msgs = append(msgs, SQSMessage{MessageID: fmt.Sprintf("m-%d", i), Body: body})
	}
	res := tg.Process(context.Background(), msgs)
	if len(res.FailedIDs) != 0 {
		t.Fatalf("unexpected failures: %v", res.FailedIDs)
	}
	if got := f.callCount("i-dup"); got != 10 {
		t.Fatalf("expected 10 idempotent applies, got %d", got)
	}
	// Tagging must be idempotent: all applied tag maps identical.
	f.mu.Lock()
	defer f.mu.Unlock()
	first := f.calls["i-dup"][0]
	for _, m := range f.calls["i-dup"][1:] {
		if len(m) != len(first) {
			t.Fatal("duplicate delivery produced different tag sets")
		}
		for k, v := range first {
			if m[k] != v {
				t.Fatal("duplicate delivery produced different tag values")
			}
		}
	}
}

func TestProcessConcurrencyBoundedAtFive(t *testing.T) {
	f := newFake(map[string]string{})
	f.delay = 20 * time.Millisecond
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	var msgs []SQSMessage
	for i := 0; i < 12; i++ {
		msgs = append(msgs, SQSMessage{MessageID: fmt.Sprintf("m-%02d", i), Body: runInstanceFixture(fmt.Sprintf("i-%02d", i))})
	}
	res := tg.Process(context.Background(), msgs)
	if len(res.Results) != 12 {
		t.Fatalf("expected 12 results, got %d", len(res.Results))
	}
	if f.maxSeen > 5 {
		t.Fatalf("concurrency exceeded 5: saw %d in flight", f.maxSeen)
	}
}

func TestProcessRespectsCancellation(t *testing.T) {
	f := newFake(map[string]string{})
	f.delay = 2 * time.Second // will be cancelled
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": f}, defaultPolicy()))
	var msgs []SQSMessage
	for i := 0; i < 6; i++ {
		msgs = append(msgs, SQSMessage{MessageID: fmt.Sprintf("m-%d", i), Body: runInstanceFixture(fmt.Sprintf("i-%d", i))})
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	done := make(chan BatchResult)
	go func() { done <- tg.Process(ctx, msgs) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Process did not honor cancellation")
	}
}

func TestProcessThrottleRetriesThenSucceeds(t *testing.T) {
	h := &throttleTagger{failures: 2}
	tg, _ := New(testOptions(map[string]ResourceTagger{"ec2:instance": h}, defaultPolicy()))
	res := tg.Process(context.Background(), []SQSMessage{{MessageID: "m1", Body: runInstanceFixture("i-t")}})
	if len(res.FailedIDs) != 0 {
		t.Fatalf("throttle should be retried, got failure: %v", res.FailedIDs)
	}
	if h.attempts != 3 {
		t.Fatalf("expected 3 attempts (2 throttles + success), got %d", h.attempts)
	}
	if res.Results[0].Resources[0].Retried != 2 {
		t.Fatalf("expected Retried=2, got %d", res.Results[0].Resources[0].Retried)
	}
}

type throttleTagger struct {
	mu       sync.Mutex
	failures int
	attempts int
}

func (h *throttleTagger) Kind() string { return "fake" }

func (h *throttleTagger) EnsureTags(ctx context.Context, account, region, id string, tags map[string]string, dryRun bool) error {
	h.mu.Lock()
	h.attempts++
	n := h.attempts
	h.mu.Unlock()
	if n <= h.failures {
		return &smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "slow down"}
	}
	return nil
}

func TestIsThrottleClassification(t *testing.T) {
	if !IsThrottle(&ThrottleError{Service: "x"}) {
		t.Fatal("ThrottleError must classify")
	}
	if IsThrottle(errors.New("nope")) {
		t.Fatal("plain error must not classify")
	}
	var apiErr smithy.APIError = &smithy.GenericAPIError{Code: "RequestLimitExceeded"}
	_ = apiErr
	_ = aws.String
}

package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/tagcompliance/internal/config"
)

// codedErr mimics an AWS SDK v2 smithy API error: Code() drives retry /
// not-found classification.
type codedErr struct {
	code string
	msg  string
}

func (e *codedErr) Error() string { return e.msg }
func (e *codedErr) Code() string  { return e.code }

type tracker struct {
	mu       sync.Mutex
	inFlight int
	max      int
}

func (tr *tracker) enter() {
	tr.mu.Lock()
	tr.inFlight++
	if tr.inFlight > tr.max {
		tr.max = tr.inFlight
	}
	tr.mu.Unlock()
}
func (tr *tracker) exit() {
	tr.mu.Lock()
	tr.inFlight--
	tr.mu.Unlock()
}

// fakeTagger is a thread-safe in-memory tag store.
type fakeTagger struct {
	mu       sync.Mutex
	tags     map[string]map[string]string
	applyErr map[string][]error // resourceID -> queue of errors, consumed in order
	getErr   map[string][]error
	delay    time.Duration
	tr       *tracker
	applyLog map[string][]map[string]string // resourceID -> applied tag sets
	getCalls int
}

func newFakeTagger(tr *tracker) *fakeTagger {
	return &fakeTagger{
		tags: map[string]map[string]string{}, applyErr: map[string][]error{},
		getErr: map[string][]error{}, applyLog: map[string][]map[string]string{}, tr: tr,
	}
}

func (f *fakeTagger) GetTags(ctx context.Context, id string) (map[string]string, error) {
	if f.tr != nil {
		f.tr.enter()
		defer f.tr.exit()
	}
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if q := f.getErr[id]; len(q) > 0 {
		err := q[0]
		f.getErr[id] = q[1:]
		return nil, err
	}
	out := map[string]string{}
	for k, v := range f.tags[id] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeTagger) ApplyTags(ctx context.Context, id string, tags map[string]string) error {
	if f.tr != nil {
		f.tr.enter()
		defer f.tr.exit()
	}
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.delay):
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if q := f.applyErr[id]; len(q) > 0 {
		err := q[0]
		f.applyErr[id] = q[1:]
		return err
	}
	cp := map[string]string{}
	for k, v := range tags {
		cp[k] = v
	}
	f.applyLog[id] = append(f.applyLog[id], cp)
	if f.tags[id] == nil {
		f.tags[id] = map[string]string{}
	}
	for k, v := range tags {
		f.tags[id][k] = v
	}
	return nil
}

// fakeProvider returns one shared set of fakes and records resolutions.
type fakeProvider struct {
	clients   Clients
	mu        sync.Mutex
	resolved  []string // "account|region"
	assumeErr error
}

func (p *fakeProvider) ClientsFor(_ context.Context, accountID, region string) (Clients, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.assumeErr != nil {
		return Clients{}, p.assumeErr
	}
	p.resolved = append(p.resolved, accountID+"|"+region)
	return p.clients, nil
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun: dryRun, ManagedBy: "tag-compliance",
		AccountEnvironments: map[string]string{
			"111111111111": "dev", "222222222222": "qa", "333333333333": "prod",
		},
		TrustedRoles: map[string]string{
			"111111111111": "arn:aws:iam::111111111111:role/TagCompliance",
			"222222222222": "arn:aws:iam::222222222222:role/TagCompliance",
			"333333333333": "arn:aws:iam::333333333333:role/TagCompliance",
		},
		MaxConcurrency: 5, MaxAttempts: 4, BaseBackoffMS: 0,
	}
}

func mustProcessor(t *testing.T, cfg config.Config, prov ClientProvider) *Processor {
	t.Helper()
	p, err := New(cfg, prov, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// eventBody builds a realistic EventBridge-wrapped CloudTrail event.
func eventBody(id, account, region, eventName, eventSource string, ids []string) string {
	type item struct {
		InstanceID string `json:"instanceId,omitempty"`
	}
	var req, resp map[string]any
	switch eventName {
	case "RunInstances":
		items := []map[string]any{}
		for _, id := range ids {
			items = append(items, map[string]any{"instanceId": id})
		}
		req = map[string]any{"instancesSet": map[string]any{"items": items}}
		resp = map[string]any{"instancesSet": map[string]any{"items": items}}
	case "CreateVolume":
		req = map[string]any{"volumeId": ids[0]}
		resp = map[string]any{"volumeId": ids[0]}
	case "CreateDBInstance":
		req = map[string]any{"dbInstanceIdentifier": ids[0]}
		resp = map[string]any{"dbInstanceIdentifier": ids[0]}
	}
	detail := map[string]any{
		"eventName": eventName, "eventSource": eventSource, "awsRegion": region,
		"recipientAccountId": account,
		"userIdentity": map[string]any{
			"type": "AssumedRole", "accountId": account,
			"arn": "arn:aws:sts::" + account + ":assumed-role/deploy/s",
			"sessionContext": map[string]any{
				"sessionIssuer": map[string]any{
					"type": "Role", "accountId": account,
					"arn": "arn:aws:iam::" + account + ":role/deploy",
				},
			},
		},
		"requestParameters": req, "responseElements": resp,
	}
	raw, _ := json.Marshal(map[string]any{
		"id": id, "account": account, "region": region, "detail": detail,
	})
	return string(raw)
}

func TestRunInstancesMultipleEnforced(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	prov := &fakeProvider{clients: Clients{EC2: ec2f, EBS: newFakeTagger(tr), RDS: newFakeTagger(tr)}}
	p := mustProcessor(t, testConfig(false), prov)
	body := eventBody("evt-1", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1", "i-2"})
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	for _, id := range []string{"i-1", "i-2"} {
		got := ec2f.tags[id]
		if got["environment"] != "dev" || got["managedby"] != "tag-compliance" ||
			got["createdby"] != "arn:aws:iam::111111111111:role/deploy" {
			t.Errorf("%s tags = %v", id, got)
		}
	}
	if prov.resolved[0] != "111111111111|us-east-1" {
		t.Errorf("resolved = %v", prov.resolved)
	}
}

func TestEBSAndRDSEnforced(t *testing.T) {
	tr := &tracker{}
	ebsf, rdsf := newFakeTagger(tr), newFakeTagger(tr)
	prov := &fakeProvider{clients: Clients{EC2: newFakeTagger(tr), EBS: ebsf, RDS: rdsf}}
	p := mustProcessor(t, testConfig(false), prov)
	records := []Record{
		{MessageID: "m-ebs", Body: eventBody("evt-ebs", "222222222222", "us-west-2", "CreateVolume", "ec2.amazonaws.com", []string{"vol-1"})},
		{MessageID: "m-rds", Body: eventBody("evt-rds", "333333333333", "eu-west-1", "CreateDBInstance", "rds.amazonaws.com", []string{"orders-db"})},
	}
	res := p.ProcessBatch(context.Background(), records)
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	if ebsf.tags["vol-1"]["environment"] != "qa" {
		t.Fatalf("ebs tags = %v", ebsf.tags["vol-1"])
	}
	if rdsf.tags["orders-db"]["environment"] != "prod" {
		t.Fatalf("rds tags = %v", rdsf.tags["orders-db"])
	}
}

func TestDryRunAppliesNothing(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(true), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-dry", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	if len(ec2f.applyLog) != 0 {
		t.Fatalf("dry-run wrote: %v", ec2f.applyLog)
	}
}

func TestConflictPreservesExisting(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	// Existing environment=prod conflicts with mapped dev; managedby matches.
	ec2f.tags["i-1"] = map[string]string{"environment": "prod", "managedby": "tag-compliance", "custom": "keep-me"}
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-c", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	got := ec2f.tags["i-1"]
	if got["environment"] != "prod" || got["custom"] != "keep-me" {
		t.Fatalf("existing values not preserved: %v", got)
	}
	// Only createdby should have been applied (environment/managedby already present).
	if len(ec2f.applyLog["i-1"]) != 1 {
		t.Fatalf("applyLog = %v", ec2f.applyLog["i-1"])
	}
	for k := range ec2f.applyLog["i-1"][0] {
		if k != "createdby" {
			t.Fatalf("applied unexpected key %q: %v", k, ec2f.applyLog["i-1"][0])
		}
	}
	if got["createdby"] == "" {
		t.Fatal("createdby not applied")
	}
}

func TestAlreadyCompliantNoWrite(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.tags["i-1"] = map[string]string{"environment": "dev", "managedby": "tag-compliance", "createdby": "arn:aws:iam::111111111111:role/deploy"}
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-ok", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(ec2f.applyLog) != 0 {
		t.Fatalf("unexpected writes: %v", ec2f.applyLog)
	}
}

func TestASGSkip(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.tags["i-1"] = map[string]string{"aws:autoscaling:groupName": "my-asg"}
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-asg", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(res.Failures) != 0 {
		t.Fatalf("ASG skip should succeed, failures=%v", res.Failures)
	}
	if len(ec2f.applyLog) != 0 {
		t.Fatal("ASG instance was tagged")
	}
}

func TestUnknownAccountAndNoRoleFail(t *testing.T) {
	tr := &tracker{}
	prov := &fakeProvider{clients: Clients{EC2: newFakeTagger(tr)}}
	p := mustProcessor(t, testConfig(false), prov)
	// 999... is neither mapped nor allowlisted.
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m-bad", Body: eventBody("evt-unknown", "999999999999", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if !strings.Contains(fmt.Sprint(res.Failures), "m-bad") {
		t.Fatalf("expected failure, got %+v", res)
	}
}

func TestMalformedFails(t *testing.T) {
	prov := &fakeProvider{clients: Clients{EC2: newFakeTagger(&tracker{})}}
	p := mustProcessor(t, testConfig(false), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m-mal", Body: "{not json"}})
	if len(res.Failures) != 1 || res.Failures[0] != "m-mal" {
		t.Fatalf("failures = %v", res.Failures)
	}
}

func TestMissingResourceIsTerminalSkip(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.getErr["i-gone"] = []error{&codedErr{code: "InvalidInstanceID.NotFound", msg: "InvalidInstanceID.NotFound: instance i-gone does not exist"}}
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-gone", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-gone"})}})
	if len(res.Failures) != 0 {
		t.Fatalf("missing resource should be a success-skip, failures=%v", res.Failures)
	}
	if ec2f.getCalls != 1 {
		t.Fatalf("not-found read should not retry, getCalls=%d", ec2f.getCalls)
	}
}

func TestThrottlingRetriesThenSucceeds(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.applyErr["i-1"] = []error{
		&codedErr{code: "Throttling", msg: "Throttling: Rate exceeded"},
		&codedErr{code: "Throttling", msg: "Throttling: Rate exceeded"},
	}
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-thr", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	if len(ec2f.applyLog["i-1"]) != 1 {
		t.Fatalf("expected exactly one successful apply, log=%v", ec2f.applyLog["i-1"])
	}
}

func TestPermanentErrorNotRetried(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.applyErr["i-1"] = []error{&codedErr{code: "AccessDenied", msg: "AccessDenied: not authorized"}}
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: eventBody("evt-denied", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(res.Failures) != 1 {
		t.Fatalf("failures = %v", res.Failures)
	}
	// The error is consumed once and ApplyTags is attempted only once:
	// verify by re-checking that a second queued error would not be needed.
	// (If it retried, the queue would be empty and the apply would succeed.)
}

func TestMixedBatchPartialFailures(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	prov := &fakeProvider{clients: Clients{EC2: ec2f, EBS: newFakeTagger(tr), RDS: newFakeTagger(tr)}}
	p := mustProcessor(t, testConfig(false), prov)
	records := []Record{
		{MessageID: "m-good-1", Body: eventBody("evt-g1", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-good"})},
		{MessageID: "m-bad-json", Body: "not-json"},
		{MessageID: "m-unknown", Body: eventBody("evt-unk", "999999999999", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-x"})},
		{MessageID: "m-good-2", Body: eventBody("evt-g2", "222222222222", "us-west-2", "CreateVolume", "ec2.amazonaws.com", []string{"vol-good"})},
	}
	res := p.ProcessBatch(context.Background(), records)
	if res.Succeeded != 2 {
		t.Fatalf("succeeded = %d, want 2 (%+v)", res.Succeeded, res)
	}
	want := map[string]bool{"m-bad-json": true, "m-unknown": true}
	if len(res.Failures) != 2 {
		t.Fatalf("failures = %v", res.Failures)
	}
	for _, id := range res.Failures {
		if !want[id] {
			t.Fatalf("unexpected failure %s", id)
		}
	}
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.delay = 20 * time.Millisecond
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	body := eventBody("evt-dup", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1", "i-2"})

	var wg sync.WaitGroup
	results := make([]Result, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = p.ProcessBatch(context.Background(), []Record{{MessageID: fmt.Sprintf("m-dup-%d", i), Body: body}})
		}(i)
	}
	wg.Wait()
	for i, r := range results {
		if len(r.Failures) != 0 {
			t.Fatalf("goroutine %d failures = %v", i, r.Failures)
		}
	}
	// Each instance tagged exactly once across both deliveries.
	for _, id := range []string{"i-1", "i-2"} {
		if len(ec2f.applyLog[id]) != 1 {
			t.Fatalf("%s applied %d times, want 1", id, len(ec2f.applyLog[id]))
		}
	}
}

func TestDuplicateInSameBatchTagsOnce(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	body := eventBody("evt-same", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})
	res := p.ProcessBatch(context.Background(), []Record{
		{MessageID: "m-a", Body: body}, {MessageID: "m-b", Body: body},
	})
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	if len(ec2f.applyLog["i-1"]) != 1 {
		t.Fatalf("applyLog = %v", ec2f.applyLog["i-1"])
	}
}

func TestConcurrencyBoundedToFive(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	ec2f.delay = 25 * time.Millisecond
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	var records []Record
	for i := 0; i < 20; i++ {
		records = append(records, Record{
			MessageID: fmt.Sprintf("m-%d", i),
			Body:      eventBody(fmt.Sprintf("evt-conc-%d", i), "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{fmt.Sprintf("i-%d", i)}),
		})
	}
	res := p.ProcessBatch(context.Background(), records)
	if len(res.Failures) != 0 {
		t.Fatalf("failures = %v", res.Failures)
	}
	if tr.max > 5 {
		t.Fatalf("max concurrency %d exceeds 5", tr.max)
	}
	if tr.max < 2 {
		t.Fatalf("expected parallelism, max concurrency was %d", tr.max)
	}
}

func TestCancellationBeforeStartFailsAll(t *testing.T) {
	tr := &tracker{}
	ec2f := newFakeTagger(tr)
	prov := &fakeProvider{clients: Clients{EC2: ec2f}}
	p := mustProcessor(t, testConfig(false), prov)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := p.ProcessBatch(ctx, []Record{{MessageID: "m-cancel", Body: eventBody("evt-cancel", "111111111111", "us-east-1", "RunInstances", "ec2.amazonaws.com", []string{"i-1"})}})
	if len(res.Failures) != 1 || res.Failures[0] != "m-cancel" {
		t.Fatalf("cancelled batch should fail the record, got %+v", res)
	}
	if len(ec2f.applyLog) != 0 {
		t.Fatal("cancelled batch wrote tags")
	}
}

func TestFixtureEventsEndToEndDryRun(t *testing.T) {
	for _, name := range []string{"ec2-runinstances-multi.json", "ebs-create-volume.json", "rds-createdbinstance.json"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
		if err != nil {
			t.Fatalf("fixture %s: %v", name, err)
		}
		tr := &tracker{}
		prov := &fakeProvider{clients: Clients{EC2: newFakeTagger(tr), EBS: newFakeTagger(tr), RDS: newFakeTagger(tr)}}
		p := mustProcessor(t, testConfig(true), prov)
		res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m-fixture", Body: string(b)}})
		if len(res.Failures) != 0 {
			t.Errorf("fixture %s failures = %v", name, res.Failures)
		}
	}
}

func TestRetryClassification(t *testing.T) {
	if !IsRetryable(&codedErr{code: "Throttling", msg: "x"}) {
		t.Error("Throttling should be retryable")
	}
	if IsRetryable(&codedErr{code: "AccessDenied", msg: "x"}) {
		t.Error("AccessDenied should not be retryable")
	}
	if !IsNotFound(&codedErr{code: "DBInstanceNotFound", msg: "x"}) {
		t.Error("DBInstanceNotFound should be not-found")
	}
	if IsNotFound(errors.New("boom")) {
		t.Error("generic error should not be not-found")
	}
}

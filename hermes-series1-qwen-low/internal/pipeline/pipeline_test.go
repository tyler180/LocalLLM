package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/tag-compliance/internal/clients"
	"github.com/example/tag-compliance/internal/policy"
)

// ---- fakes -----------------------------------------------------------------

type appliedCall struct {
	AccountID string
	Region    string
	Type      string
	IDs       []string
	Tags      map[string]string
}

type fakeClient struct {
	mu        sync.Mutex
	tags      map[string]map[string]string // resourceID -> current tags
	applied   []appliedCall
	readErr   error
	writeErr  error
	readDelay time.Duration
}

func (f *fakeClient) ReadTags(_ context.Context, tgt clients.Target) (map[string]map[string]string, error) {
	if f.readDelay > 0 {
		time.Sleep(f.readDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := map[string]map[string]string{}
	for _, id := range tgt.ResourceIDs {
		cp := map[string]string{}
		for k, v := range f.tags[id] {
			cp[k] = v
		}
		out[id] = cp
	}
	return out, nil
}

func (f *fakeClient) AddTags(_ context.Context, tgt clients.Target, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	cp := map[string]string{}
	for k, v := range tags {
		cp[k] = v
	}
	f.applied = append(f.applied, appliedCall{
		AccountID: tgt.AccountID, Region: tgt.Region, Type: tgt.ResourceType,
		IDs: append([]string(nil), tgt.ResourceIDs...), Tags: cp,
	})
	for _, id := range tgt.ResourceIDs {
		if f.tags[id] == nil {
			f.tags[id] = map[string]string{}
		}
		for k, v := range tags {
			f.tags[id][k] = v
		}
	}
	return nil
}

type fakeFactory struct {
	mu      sync.Mutex
	clients map[string]clients.AccountClient
	err     error
}

func (f *fakeFactory) For(_ context.Context, accountID, region, resourceType string) (clients.AccountClient, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.clients[accountID+"|"+region+"|"+resourceType]
	if !ok {
		return nil, fmt.Errorf("no fake client for %s|%s|%s", accountID, region, resourceType)
	}
	return c, nil
}

// ---- helpers ---------------------------------------------------------------

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return string(b)
}

func testConfig() *policy.Config {
	return &policy.Config{
		DryRun: true, // default safe
		EnvironmentByAcct: map[string]string{
			"111111111111": "dev",
			"222222222222": "prod",
			"333333333333": "qa",
		},
		ManagedByDefault: "tag-compliance-pipeline",
		RoleAllowlist:    []string{"arn:aws:iam::*:role/TagComplianceRole"},
		MaxConcurrency:   5,
		HomeAccount:      "999999999999",
	}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// ---- tests -----------------------------------------------------------------

func TestDryRunAppliesNothing(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{}}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|instance": fc,
	}}
	cfg := testConfig() // DryRun: true
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "run-instances-two.json"),
	}})
	if len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v", failures)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.applied) != 0 {
		t.Fatalf("dry-run must not call AddTags: %+v", fc.applied)
	}
	if len(fc.tags) != 0 {
		t.Fatalf("dry-run must not mutate state: %+v", fc.tags)
	}
}

func TestEnforcesMandatedTagsOnBothInstances(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{
		// Tags supplied by the creator at creation time already exist; the
		// pipeline must preserve them while adding the mandated tags.
		"i-0aaa1111111111111": {"Name": "web", "team": "platform"},
		"i-0bbb2222222222222": {"Name": "web", "team": "platform"},
	}}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|instance": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "run-instances-two.json"),
	}})
	if len(failures) != 0 {
		t.Fatalf("failures: %+v", failures)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.applied) != 1 {
		t.Fatalf("expected one batched CreateTags call, got %d", len(fc.applied))
	}
	call := fc.applied[0]
	if len(call.IDs) != 2 {
		t.Fatalf("expected both instances in one call: %v", call.IDs)
	}
	for _, k := range []string{"environment", "managedby", "createdby"} {
		if _, ok := call.Tags[k]; !ok {
			t.Fatalf("missing mandated tag %q in %+v", k, call.Tags)
		}
	}
	if call.Tags["environment"] != "dev" || call.Tags["createdby"] != "assumed-role/Deployer" {
		t.Fatalf("bad derived tags: %+v", call.Tags)
	}
	if _, ok := call.Tags["Name"]; ok {
		t.Fatal("pipeline must not re-apply creator-requested tags, only mandate its own")
	}
	if fc.tags["i-0aaa1111111111111"]["Name"] != "web" || fc.tags["i-0aaa1111111111111"]["team"] != "platform" {
		t.Fatalf("existing creator tags lost: %+v", fc.tags)
	}
}

func TestPreservesExistingAndReportsConflicts(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{
		// Existing tags disagree with pipeline-desired values on two keys.
		"vol-0abc1234567890def": {
			"Name":        "keepme",
			"createdby":   "someone-else",
			"environment": "qa",
		},
	}}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|volume": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "create-volume.json"),
	}})
	if len(failures) != 0 {
		t.Fatalf("failures: %+v", failures)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.applied) != 1 {
		t.Fatalf("expected apply call: %+v", fc.applied)
	}
	// Conflicting desired keys (createdby, environment) must be reported and
	// preserved, never overwritten. Only managedby is missing -> applied.
	if got := fc.tags["vol-0abc1234567890def"]["createdby"]; got != "someone-else" {
		t.Fatalf("existing tag overwritten: %q", got)
	}
	if got := fc.tags["vol-0abc1234567890def"]["environment"]; got != "qa" {
		t.Fatalf("existing tag overwritten: %q", got)
	}
	if _, ok := fc.applied[0].Tags["createdby"]; ok {
		t.Fatal("conflicting tag must not be applied")
	}
	if _, ok := fc.applied[0].Tags["environment"]; ok {
		t.Fatal("conflicting tag must not be applied")
	}
	if fc.applied[0].Tags["managedby"] != "tag-compliance-pipeline" {
		t.Fatalf("missing tag: %+v", fc.applied[0].Tags)
	}
}

func TestSkipsAutoscalingManagedInstances(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{
		"i-0aaa1111111111111": {"aws:autoscaling:groupName": "web-asg"},
		"i-0bbb2222222222222": {},
	}}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|instance": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "run-instances-two.json"),
	}})
	if len(failures) != 0 {
		t.Fatalf("failures: %+v", failures)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.applied) != 1 {
		t.Fatalf("expected exactly one apply (only the non-ASG instance): %+v", fc.applied)
	}
	for _, id := range fc.applied[0].IDs {
		if id == "i-0aaa1111111111111" {
			t.Fatal("autoscaling-managed instance was tagged")
		}
	}
	if _, ok := fc.tags["i-0aaa1111111111111"]["environment"]; ok {
		t.Fatal("ASG instance mutated")
	}
}

func TestDBInstanceCrossAccountUsesFactory(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{
		"arn:aws:rds:us-west-2:222222222222:db:orders": {},
	}}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"222222222222|us-west-2|db": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "create-dbinstance.json"),
	}})
	if len(failures) != 0 {
		t.Fatalf("failures: %+v", failures)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.applied) != 1 || fc.applied[0].AccountID != "222222222222" || fc.applied[0].Region != "us-west-2" {
		t.Fatalf("bad apply: %+v", fc.applied)
	}
	if fc.applied[0].Tags["environment"] != "prod" || fc.applied[0].Tags["createdby"] != "assumed-role/DataAdmin" {
		t.Fatalf("bad derived tags: %+v", fc.applied[0].Tags)
	}
}

func TestMalformedMessageIsPermanentFailure(t *testing.T) {
	p := New(Deps{Cfg: testConfig(), Factory: &fakeFactory{}, Log: quietLogger()})
	failures := p.ProcessBatch(context.Background(), []Message{
		{MessageID: "bad", Body: loadFixture(t, "malformed.json")},
		{MessageID: "bad2", Body: loadFixture(t, "malformed-detail.json")},
	})
	if len(failures) != 2 {
		t.Fatalf("expected 2 failures, got %+v", failures)
	}
	for _, f := range failures {
		if f.Kind != policy.ClassPermanent {
			t.Fatalf("expected permanent, got %v (%s)", f.Kind, f.Reason)
		}
	}
}

func TestMissingResourceIsAckedNotRetried(t *testing.T) {
	fc := &fakeClient{readErr: errors.New("InvalidVolume.NotFound: The volume 'vol-x' does not exist")}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|volume": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "create-volume.json"),
	}})
	if len(failures) != 0 {
		t.Fatalf("missing resource must ack, got %+v", failures)
	}
}

func TestThrottlingIsTransientFailure(t *testing.T) {
	fc := &fakeClient{writeErr: errors.New("ThrottlingException: Rate exceeded")}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|volume": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	failures := p.ProcessBatch(context.Background(), []Message{{
		MessageID: "m1", Body: loadFixture(t, "create-volume.json"),
	}})
	if len(failures) != 1 || failures[0].Kind != policy.ClassTransient {
		t.Fatalf("expected transient failure, got %+v", failures)
	}
}

func TestUnmappedAccountIsPermanentFailure(t *testing.T) {
	p := New(Deps{Cfg: testConfig(), Factory: &fakeFactory{}, Log: quietLogger()})
	body := `{"detail":{"eventName":"CreateVolume","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::777777777777:user/x","accountId":"777777777777"},"responseElements":{"volumeId":"vol-1"}}}`
	failures := p.ProcessBatch(context.Background(), []Message{{MessageID: "m1", Body: body}})
	if len(failures) != 1 || failures[0].Kind != policy.ClassPermanent {
		t.Fatalf("expected permanent failure, got %+v", failures)
	}
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	// The read delay widens the race window: many goroutines deliver the same
	// event concurrently; dedup must collapse them into one computation and
	// therefore exactly one tagging call.
	fc := &fakeClient{
		tags:      map[string]map[string]string{},
		readDelay: 25 * time.Millisecond,
	}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|volume": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	cfg.MaxConcurrency = 5
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	body := loadFixture(t, "create-volume.json")
	const n = 12
	var wg sync.WaitGroup
	var failCount atomic.Int64
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			failures := p.ProcessBatch(context.Background(), []Message{{
				MessageID: fmt.Sprintf("dup-%d", i), Body: body,
			}})
			failCount.Add(int64(len(failures)))
		}(i)
	}
	wg.Wait()

	if failCount.Load() != 0 {
		t.Fatalf("unexpected failures: %d", failCount.Load())
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.applied) != 1 {
		t.Fatalf("duplicate delivery caused %d apply calls, want exactly 1", len(fc.applied))
	}
	if got := fc.tags["vol-0abc1234567890def"]["createdby"]; got != "user/tyler" {
		t.Fatalf("tags not applied correctly: %+v", fc.tags)
	}
}

func TestMixedBatchPartialFailures(t *testing.T) {
	okClient := &fakeClient{tags: map[string]map[string]string{}}
	throttledClient := &fakeClient{tags: map[string]map[string]string{}, writeErr: errors.New("ThrottlingException: slow down")}
	missingClient := &fakeClient{readErr: errors.New("InvalidVolume.NotFound: volume gone")}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|volume": okClient,
		"222222222222|us-west-2|db":     throttledClient,
		"333333333333|us-east-2|volume": missingClient,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	// A missing-resource volume event in the qa account (mapped).
	missingBody := `{"detail":{"eventName":"CreateVolume","awsRegion":"us-east-2","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::333333333333:user/y","accountId":"333333333333"},"responseElements":{"volumeId":"vol-gone"}}}`

	msgs := []Message{
		{MessageID: "ok", Body: loadFixture(t, "create-volume.json")},
		{MessageID: "throttled", Body: loadFixture(t, "create-dbinstance.json")},
		{MessageID: "missing", Body: missingBody},
	}
	failures := p.ProcessBatch(context.Background(), msgs)
	if len(failures) != 1 {
		t.Fatalf("expected exactly 1 failure (throttled), got %+v", failures)
	}
	if failures[0].MessageID != "throttled" || failures[0].Kind != policy.ClassTransient {
		t.Fatalf("wrong failure: %+v", failures[0])
	}
	okClient.mu.Lock()
	okApplied := len(okClient.applied)
	okClient.mu.Unlock()
	throttledClient.mu.Lock()
	thApplied := len(throttledClient.applied)
	throttledClient.mu.Unlock()
	if okApplied != 1 || thApplied != 0 {
		t.Fatalf("ok=%d throttled=%d", okApplied, thApplied)
	}
}

func TestCancellationStopsProcessing(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{}, readDelay: 200 * time.Millisecond}
	ff := &fakeFactory{clients: map[string]clients.AccountClient{
		"111111111111|us-east-1|volume": fc,
	}}
	cfg := testConfig()
	cfg.DryRun = false
	p := New(Deps{Cfg: cfg, Factory: ff, Log: quietLogger()})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	msgs := make([]Message, 6)
	body := loadFixture(t, "create-volume.json")
	for i := range msgs {
		msgs[i] = Message{MessageID: fmt.Sprintf("m%d", i), Body: body}
	}
	failures := p.ProcessBatch(ctx, msgs)
	if len(failures) != 6 {
		t.Fatalf("cancelled batch should report all as failures for redelivery, got %d", len(failures))
	}
	for _, f := range failures {
		if f.Kind != policy.ClassTransient {
			t.Fatalf("cancelled items must be transient, got %v", f.Kind)
		}
	}
}

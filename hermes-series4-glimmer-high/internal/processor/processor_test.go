package processor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tagcompliance/internal/config"
	"tagcompliance/internal/processor"
	"tagcompliance/internal/tagging"
)

func testConfig(dryRun bool) config.Config {
	return config.Config{
		DryRun:           dryRun,
		ManagedBy:        "tag-compliance-pipeline",
		HandlerAccountID: "111111111111",
		EnvironmentByAccount: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		RoleARNByAccount: map[string]string{
			"222222222222": "arn:aws:iam::222222222222:role/TagComplianceReader",
			"333333333333": "arn:aws:iam::333333333333:role/TagComplianceReader",
		},
	}
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeEC2 records tagging calls and serves canned Describe results.
// Describe returns a copy of the stored tags; Create* merges into storage
// so a second delivery sees the tags already present.
type fakeEC2 struct {
	mu            sync.Mutex
	instances     map[string]map[string]string
	volumes       map[string]map[string]string
	instanceCalls []tagging.Tag // flattened record of CreateInstanceTags tags
	volumeCalls   []tagging.Tag
	describeErr   error
	// concurrency tracking for the bound test
	active        atomic.Int32
	maxActive     atomic.Int32
	describeDelay time.Duration
}

func newFakeEC2() *fakeEC2 {
	return &fakeEC2{
		instances: map[string]map[string]string{},
		volumes:   map[string]map[string]string{},
	}
}

func (f *fakeEC2) DescribeInstances(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	cur := f.active.Add(1)
	for {
		old := f.maxActive.Load()
		if cur <= old || f.maxActive.CompareAndSwap(old, cur) {
			break
		}
	}
	defer f.active.Add(-1)
	if f.describeDelay > 0 {
		time.Sleep(f.describeDelay)
	}
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]map[string]string, len(ids))
	for _, id := range ids {
		if tags, ok := f.instances[id]; ok {
			cp := make(map[string]string, len(tags))
			for k, v := range tags {
				cp[k] = v
			}
			out[id] = cp
		}
	}
	return out, nil
}

func (f *fakeEC2) CreateInstanceTags(ctx context.Context, ids []string, tags []tagging.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instanceCalls = append(f.instanceCalls, tags...)
	for _, id := range ids {
		if f.instances[id] == nil {
			f.instances[id] = map[string]string{}
		}
		for _, tg := range tags {
			f.instances[id][tg.Key] = tg.Value
		}
	}
	return nil
}

func (f *fakeEC2) DescribeVolumes(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]map[string]string, len(ids))
	for _, id := range ids {
		if tags, ok := f.volumes[id]; ok {
			cp := make(map[string]string, len(tags))
			for k, v := range tags {
				cp[k] = v
			}
			out[id] = cp
		}
	}
	return out, nil
}

func (f *fakeEC2) CreateVolumeTags(ctx context.Context, ids []string, tags []tagging.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumeCalls = append(f.volumeCalls, tags...)
	for _, id := range ids {
		if f.volumes[id] == nil {
			f.volumes[id] = map[string]string{}
		}
		for _, tg := range tags {
			f.volumes[id][tg.Key] = tg.Value
		}
	}
	return nil
}

type fakeRDS struct {
	mu       sync.Mutex
	dbs      map[string]tagging.RDSResource
	calls    []tagging.Tag
	arnCalls []string
}

func (f *fakeRDS) DescribeDBInstances(ctx context.Context, identifiers []string) (map[string]tagging.RDSResource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]tagging.RDSResource, len(identifiers))
	for _, id := range identifiers {
		if r, ok := f.dbs[id]; ok {
			out[id] = r
		}
	}
	return out, nil
}

func (f *fakeRDS) AddTagsToResource(ctx context.Context, resourceARN string, tags []tagging.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.arnCalls = append(f.arnCalls, resourceARN)
	f.calls = append(f.calls, tags...)
	return nil
}

type fakeFactory struct {
	ec2 *fakeEC2
	rds *fakeRDS
}

func (f *fakeFactory) EC2For(ctx context.Context, accountID, region string) (tagging.EC2Client, error) {
	return f.ec2, nil
}
func (f *fakeFactory) RDSFor(ctx context.Context, accountID, region string) (tagging.RDSClient, error) {
	return f.rds, nil
}

func recordsFor(t *testing.T, bodies ...string) processor.SQSEvent {
	t.Helper()
	ev := processor.SQSEvent{}
	for i, b := range bodies {
		ev.Records = append(ev.Records, processor.SQSRecord{
			MessageID: fmt.Sprintf("msg-%d", i+1), Body: b,
		})
	}
	return ev
}

func tagValue(tags []tagging.Tag, key string) (string, bool) {
	for _, tg := range tags {
		if tg.Key == key {
			return tg.Value, true
		}
	}
	return "", false
}

func TestEC2MultiInstanceTagsAll(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.instances["i-0aaaaaaa111111111"] = map[string]string{}
	ec2fake.instances["i-0bbbbbbb222222222"] = map[string]string{}
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if len(results) != 1 || results[0].Status != "tagged" {
		t.Fatalf("results = %+v", results)
	}
	for _, id := range []string{"i-0aaaaaaa111111111", "i-0bbbbbbb222222222"} {
		got := ec2fake.instances[id]
		if got["environment"] != "qa" || got["createdby"] != "DeployRole" || got["managedby"] != "tag-compliance-pipeline" {
			t.Errorf("instance %s tags = %v", id, got)
		}
	}
}

func TestDryRunMakesNoTagCalls(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.instances["i-0aaaaaaa111111111"] = map[string]string{}
	ec2fake.instances["i-0bbbbbbb222222222"] = map[string]string{}
	p := processor.New(testConfig(true), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if results[0].Status != "dry-run" {
		t.Errorf("status = %q, want dry-run", results[0].Status)
	}
	if len(ec2fake.instanceCalls) != 0 {
		t.Errorf("dry-run made %d tagging calls", len(ec2fake.instanceCalls))
	}
}

func TestEBSTaggingAndRDSByARN(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.volumes["vol-0123456789abcdef0"] = map[string]string{}
	rdsFake := &fakeRDS{dbs: map[string]tagging.RDSResource{
		"mydb-prod": {ARN: "arn:aws:rds:eu-west-1:333333333333:db:mydb-prod", Tags: map[string]string{}},
	}}
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: rdsFake}, quietLogger())
	results, err := p.ProcessBatch(context.Background(),
		recordsFor(t, loadFixture(t, "ebs_create_volume.json"), loadFixture(t, "rds_create_db_instance.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	for _, r := range results {
		if r.Status != "tagged" {
			t.Errorf("result %+v", r)
		}
	}
	if v, _ := tagValue(ec2fake.volumeCalls, "environment"); v != "dev" {
		t.Errorf("EBS environment = %q, want dev (handler account)", v)
	}
	if v, _ := tagValue(ec2fake.volumeCalls, "createdby"); v != "alice" {
		t.Errorf("EBS createdby = %q, want alice", v)
	}
	if len(rdsFake.arnCalls) != 1 || rdsFake.arnCalls[0] != "arn:aws:rds:eu-west-1:333333333333:db:mydb-prod" {
		t.Errorf("RDS arnCalls = %v", rdsFake.arnCalls)
	}
	if v, _ := tagValue(rdsFake.calls, "environment"); v != "prod" {
		t.Errorf("RDS environment = %q, want prod", v)
	}
	if v, _ := tagValue(rdsFake.calls, "createdby"); v != "DbAdminRole" {
		t.Errorf("RDS createdby = %q, want DbAdminRole", v)
	}
}

func TestPreserveExistingAndConflict(t *testing.T) {
	ec2fake := newFakeEC2()
	// Existing createdby must survive; environment matches, so only managedby is new.
	ec2fake.instances["i-0aaaaaaa111111111"] = map[string]string{"environment": "qa", "createdby": "original-user"}
	ec2fake.instances["i-0bbbbbbb222222222"] = map[string]string{"environment": "prod"} // conflict: enforced qa
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if results[0].Status != "conflict" {
		t.Errorf("status = %q, want conflict", results[0].Status)
	}
	if ec2fake.instances["i-0aaaaaaa111111111"]["createdby"] != "original-user" {
		t.Error("existing createdby was overwritten")
	}
	if ec2fake.instances["i-0bbbbbbb222222222"]["environment"] != "prod" {
		t.Error("conflicting environment was overwritten")
	}
}

func TestASGSkip(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.instances["i-0ccccccc333333333"] = map[string]string{"aws:autoscaling:groupName": "web-asg"}
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_asg_managed.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if results[0].Status != "skipped" {
		t.Errorf("status = %q, want skipped", results[0].Status)
	}
	if len(ec2fake.instanceCalls) != 0 {
		t.Error("ASG-managed instance was tagged")
	}
}

func TestFailedAPIAndUnsupportedSkipped(t *testing.T) {
	p := processor.New(testConfig(false), &fakeFactory{ec2: newFakeEC2(), rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(),
		recordsFor(t, loadFixture(t, "ec2_failed_api.json"), loadFixture(t, "ec2_unsupported.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	for _, r := range results {
		if r.Status != "skipped" {
			t.Errorf("result %+v, want skipped", r)
		}
	}
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.instances["i-0aaaaaaa111111111"] = map[string]string{}
	ec2fake.instances["i-0bbbbbbb222222222"] = map[string]string{}
	body := loadFixture(t, "ec2_run_instances_multi.json")
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	// Same event, two records in one batch, delivered concurrently.
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, body, body))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	statuses := map[string]int{}
	for _, r := range results {
		statuses[r.Status]++
	}
	if statuses["tagged"] != 1 || statuses["duplicate"] != 1 {
		t.Errorf("statuses = %v, want one tagged and one duplicate", statuses)
	}
	// Each instance gets exactly one set of tags: 2 instances x 3 tags.
	if len(ec2fake.instanceCalls) != 6 {
		t.Errorf("instanceCalls = %d tags, want 6 (2 instances x 3 tags)", len(ec2fake.instanceCalls))
	}
	// A fresh invocation of the same Processor also dedupes by event ID.
	results, err = p.ProcessBatch(context.Background(), recordsFor(t, body))
	if err != nil {
		t.Fatalf("second ProcessBatch: %v", err)
	}
	if results[0].Status != "duplicate" {
		t.Errorf("second delivery status = %q, want duplicate", results[0].Status)
	}
}

func TestMixedSuccessAndFailurePartialResponse(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.instances["i-0aaaaaaa111111111"] = map[string]string{}
	ec2fake.instances["i-0bbbbbbb222222222"] = map[string]string{}
	// Throttling on Describe makes every EC2 record fail; use a second
	// processor whose fake throttles, plus a good record on a healthy one
	// is not possible in one batch, so build a batch of: good EBS (healthy)
	// and malformed (always fails). Then separately verify throttling.
	rdsFake := &fakeRDS{dbs: map[string]tagging.RDSResource{}}
	ec2fake.volumes["vol-0123456789abcdef0"] = map[string]string{}
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: rdsFake}, quietLogger())
	ev := recordsFor(t,
		loadFixture(t, "ebs_create_volume.json"),       // succeeds
		"this is not JSON at all {broken",              // malformed -> failure
		loadFixture(t, "ec2_run_instances_multi.json"), // succeeds
	)
	results, err := p.ProcessBatch(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if results[0].Status != "tagged" || results[1].Status != "failed" || results[2].Status != "tagged" {
		t.Fatalf("results = %+v", results)
	}
	resp := processor.Failures(results, ev.Records)
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "msg-2" {
		t.Errorf("partial response = %+v, want only msg-2", resp)
	}
	// The JSON contract the Lambda runtime expects.
	raw, _ := json.Marshal(resp)
	var decoded struct {
		BatchItemFailures []struct {
			ItemIdentifier string `json:"itemIdentifier"`
		} `json:"batchItemFailures"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded.BatchItemFailures) != 1 {
		t.Errorf("partial response JSON = %s (err %v)", raw, err)
	}

	// Throttling: Describe returns a ThrottleError -> item failure.
	throttled := newFakeEC2()
	throttled.describeErr = &tagging.ThrottleError{Err: errors.New("RequestLimitExceeded")}
	p2 := processor.New(testConfig(false), &fakeFactory{ec2: throttled, rds: rdsFake}, quietLogger())
	results, err = p2.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatalf("throttled ProcessBatch: %v", err)
	}
	if results[0].Status != "failed" {
		t.Errorf("throttled status = %q, want failed", results[0].Status)
	}
}

func TestMissingResourceIsSkippedNotFailure(t *testing.T) {
	ec2fake := newFakeEC2() // no instances registered: Describe returns nothing
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if results[0].Status != "skipped" {
		t.Errorf("status = %q, want skipped (missing resources)", results[0].Status)
	}
}

func TestUnknownAccountAndUnallowlistedRoleFail(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.instances["i-0aaaaaaa111111111"] = map[string]string{}
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	// 222222222222 is mapped, but build a config with no role for it.
	cfg := testConfig(false)
	delete(cfg.RoleARNByAccount, "222222222222")
	p = processor.New(cfg, &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, loadFixture(t, "ec2_run_instances_multi.json")))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if results[0].Status != "failed" {
		t.Errorf("unallowlisted cross-account status = %q, want failed", results[0].Status)
	}
}

func TestConcurrencyBoundedToFive(t *testing.T) {
	ec2fake := newFakeEC2()
	ec2fake.describeDelay = 25 * time.Millisecond
	bodies := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("i-%09d", i)
		ec2fake.instances[id] = map[string]string{}
		ev := fmt.Sprintf(`{"version":"0","id":"conc-%02d","detail-type":"AWS API Call via CloudTrail","source":"aws.ec2","detail":{
			"eventSource":"ec2.amazonaws.com","eventName":"RunInstances","awsRegion":"us-east-1",
			"userIdentity":{"type":"IAMUser","principalId":"alice","arn":"arn:aws:iam::111111111111:user/alice","accountId":"111111111111","userName":"alice"},
			"requestParameters":{"instancesSet":{"items":[{"instanceId":%q}]}},
			"responseElements":{"instancesSet":{"items":[{"instanceId":%q}]}}}}`, i, id, id)
		bodies = append(bodies, ev)
	}
	p := processor.New(testConfig(false), &fakeFactory{ec2: ec2fake, rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	results, err := p.ProcessBatch(context.Background(), recordsFor(t, bodies...))
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	for _, r := range results {
		if r.Status != "tagged" {
			t.Errorf("result %+v", r)
		}
	}
	if got := ec2fake.maxActive.Load(); got > processor.MaxConcurrency {
		t.Errorf("max concurrent Describe calls = %d, exceeds bound %d", got, processor.MaxConcurrency)
	} else if got < 2 {
		t.Errorf("expected some concurrency, maxActive = %d", got)
	}
}

func TestCancelledContextReturnsError(t *testing.T) {
	p := processor.New(testConfig(false), &fakeFactory{ec2: newFakeEC2(), rds: &fakeRDS{dbs: map[string]tagging.RDSResource{}}}, quietLogger())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.ProcessBatch(ctx, recordsFor(t, loadFixture(t, "ebs_create_volume.json"))); err == nil {
		t.Error("cancelled context should return an error")
	}
}

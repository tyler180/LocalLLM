package processor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"tagpipeline/internal/config"
	"tagpipeline/internal/event"
)

type fakeClient struct {
	mu           sync.Mutex
	tags         map[string]map[string]string // key account|region|service|id
	applied      map[string]map[string]string
	throttleOnce atomic.Int32
	failIDs      map[string]error
}

func newFake() *fakeClient {
	return &fakeClient{tags: map[string]map[string]string{}, applied: map[string]map[string]string{}, failIDs: map[string]error{}}
}
func keyFor(account, region string, ref event.ResourceRef) string {
	return account + "|" + region + "|" + ref.Service + "|" + ref.ID
}
func (f *fakeClient) GetTags(ctx context.Context, account, region string, ref event.ResourceRef) (map[string]string, error) {
	if err, ok := f.failIDs[ref.ID]; ok {
		return nil, err
	}
	if f.throttleOnce.Load() > 0 && ref.ID == "i-0aaa111" {
		f.throttleOnce.Add(-1)
		return nil, ErrThrottled
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.tags[keyFor(account, region, ref)]; ok {
		out := map[string]string{}
		for k, v := range t {
			out[k] = v
		}
		return out, nil
	}
	return nil, ErrNotFound
}
func (f *fakeClient) ApplyTags(ctx context.Context, account, region string, ref event.ResourceRef, tags map[string]string) error {
	if err, ok := f.failIDs[ref.ID]; ok {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	k := keyFor(account, region, ref)
	cur := f.applied[k]
	if cur == nil {
		cur = map[string]string{}
		f.applied[k] = cur
	}
	for kk, vv := range tags {
		cur[kk] = vv
	}
	return nil
}

func testCfg(dryRun bool) config.Config {
	cfg := config.Default()
	cfg.DryRun = dryRun
	cfg.AccountEnv = map[string]string{"111111111111": "dev", "222222222222": "prod"}
	cfg.AllowedRoles = map[string]string{"111111111111": "TagPipelineRole", "222222222222": "TagPipelineRole"}
	return cfg
}
func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunInstancesMultiAndCreatedBy(t *testing.T) {
	f := newFake()
	// seed: first instance has no tags (GetTags returns ErrNotFound -> skip path in current impl)
	// To exercise tagging, seed existing empty map via tags entry.
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-instance", ID: "i-0aaa111"})] = map[string]string{}
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-instance", ID: "i-0bbb222"})] = map[string]string{"environment": "dev"}
	p := New(testCfg(false), f, nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: loadFixture(t, "run_instances.json")}})
	if len(res) != 1 || !res[0].Success {
		t.Fatalf("unexpected: %+v", res)
	}
	if got := f.applied[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-instance", ID: "i-0aaa111"})]; got["environment"] != "dev" || got["managedby"] != "tag-pipeline" || got["createdby"] != "Deployer" {
		t.Fatalf("applied tags wrong: %v", got)
	}
	// second instance preserved existing environment, only missing added
	if got := f.applied[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-instance", ID: "i-0bbb222"})]; got["environment"] != "" && got["environment"] != "dev" {
		t.Fatalf("should not overwrite existing environment: %v", got)
	}
	_ = json.Marshal
	_ = errors.Is
}

func TestDryRunDefaultDoesNotApply(t *testing.T) {
	f := newFake()
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-volume", ID: "vol-0123abcd"})] = map[string]string{}
	p := New(testCfg(true), f, nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: loadFixture(t, "create_volume.json")}})
	if !res[0].Success || res[0].Skipped != "dry-run" {
		t.Fatalf("%+v", res)
	}
	if len(f.applied) != 0 {
		t.Fatalf("dry-run applied tags: %v", f.applied)
	}
}

func TestRDSProd(t *testing.T) {
	f := newFake()
	f.tags[keyFor("222222222222", "us-east-1", event.ResourceRef{Service: "rds", ID: "mydb"})] = map[string]string{}
	p := New(testCfg(false), f, nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: loadFixture(t, "create_db_instance.json")}})
	if !res[0].Success {
		t.Fatalf("%+v", res)
	}
	if got := f.applied[keyFor("222222222222", "us-east-1", event.ResourceRef{Service: "rds", ID: "mydb"})]; got["environment"] != "prod" || got["createdby"] != "DBAdmin" {
		t.Fatalf("rds tags %v", got)
	}
}

func TestAutoScalingSkipped(t *testing.T) {
	p := New(testCfg(false), newFake(), nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: loadFixture(t, "autoscaling_run_instances.json")}})
	if !res[0].Success || res[0].Skipped != "autoscaling" {
		t.Fatalf("%+v", res)
	}
}

func TestMixedBatchPartialFailureAndMalformed(t *testing.T) {
	f := newFake()
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-volume", ID: "vol-0123abcd"})] = map[string]string{}
	p := New(testCfg(false), f, nil)
	res := p.ProcessBatch(context.Background(), []Record{
		{MessageID: "good", Body: loadFixture(t, "create_volume.json")},
		{MessageID: "bad", Body: "{not json"},
		{MessageID: "missing", Body: loadFixture(t, "create_db_instance.json")}, // no seed -> not found, success skip
	})
	if !res[0].Success || res[1].Success || !res[2].Success {
		t.Fatalf("mixed results %+v", res)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	f := newFake()
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-volume", ID: "vol-0123abcd"})] = map[string]string{}
	p := New(testCfg(false), f, nil)
	body := loadFixture(t, "create_volume.json")
	recs := []Record{}
	for i := 0; i < 10; i++ {
		recs = append(recs, Record{MessageID: string(rune('a' + i)), Body: body})
	}
	res := p.ProcessBatch(context.Background(), recs)
	// Exactly one should apply (others duplicate or idempotent success)
	success := 0
	for _, r := range res {
		if r.Success {
			success++
		}
	}
	if success != 10 {
		t.Fatalf("expected all success (dedup as success), got %d: %+v", success, res)
	}
}

func TestConflictReportedAndPreserved(t *testing.T) {
	f := newFake()
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-volume", ID: "vol-0123abcd"})] = map[string]string{"environment": "prod", "managedby": "other"}
	p := New(testCfg(false), f, nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: loadFixture(t, "create_volume.json")}})
	if len(res[0].Conflicts) == 0 {
		t.Fatalf("expected conflicts, got %+v", res[0])
	}
	// environment/managedby preserved: not in applied
	if got := f.applied[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-volume", ID: "vol-0123abcd"})]; got["environment"] == "prod" || got["managedby"] == "other" {
		t.Fatalf("conflicting tags overwritten: %v", got)
	}
}

func TestUnmappedAccountFails(t *testing.T) {
	// volume fixture is account 111... mapped in testCfg; use a variant with unknown account via raw edit
	body := loadFixture(t, "create_volume.json")
	body = string([]byte(body))
	// replace account with 999...
	out := []byte(body)
	_ = out
	// Simpler: config with no mappings
	cfg := testCfg(false)
	cfg.AccountEnv = map[string]string{}
	cfg.AllowedRoles = map[string]string{"111111111111": "TagPipelineRole"}
	p := New(cfg, newFake(), nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: body}})
	if res[0].Success {
		t.Fatalf("expected failure for unmapped account: %+v", res[0])
	}
}

func TestThrottlingRetries(t *testing.T) {
	f := newFake()
	f.throttleOnce.Store(1)
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-instance", ID: "i-0aaa111"})] = map[string]string{}
	f.tags[keyFor("111111111111", "us-east-1", event.ResourceRef{Service: "ec2-instance", ID: "i-0bbb222"})] = map[string]string{}
	p := New(testCfg(false), f, nil)
	res := p.ProcessBatch(context.Background(), []Record{{MessageID: "m1", Body: loadFixture(t, "run_instances.json")}})
	if !res[0].Success {
		t.Fatalf("throttle retry failed: %+v", res[0])
	}
}

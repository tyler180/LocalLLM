package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
)

type mockTagger struct {
	mu       sync.Mutex
	tags     map[string]map[string]string // key acct|region|kind|id
	applyErr map[string]error
	getErr   map[string]error
	throttle int // fail first N GetTags with throttling
	applies  int
}

func newMock() *mockTagger {
	return &mockTagger{tags: map[string]map[string]string{}, applyErr: map[string]error{}, getErr: map[string]error{}}
}
func key(a, r string, res Resource) string {
	return a + "|" + r + "|" + string(res.Kind) + "|" + res.ID
}

func (m *mockTagger) GetTags(_ context.Context, a, r string, res Resource) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.throttle > 0 {
		m.throttle--
		return nil, errors.New("Throttling: rate exceeded")
	}
	if e, ok := m.getErr[key(a, r, res)]; ok {
		return nil, e
	}
	v, ok := m.tags[key(a, r, res)]
	if !ok {
		return nil, fmt.Errorf("resource not found: %s", res.ID)
	}
	out := map[string]string{}
	for k, vv := range v {
		out[k] = vv
	}
	return out, nil
}
func (m *mockTagger) ApplyTags(_ context.Context, a, r string, res Resource, tags map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.applyErr[key(a, r, res)]; ok {
		return e
	}
	m.applies++
	cur := m.tags[key(a, r, res)]
	if cur == nil {
		cur = map[string]string{}
	}
	for k, v := range tags {
		cur[k] = v
	}
	m.tags[key(a, r, res)] = cur
	return nil
}

func cfg() Config {
	return Config{AccountEnvironments: map[string]string{"111111111111": "dev", "222222222222": "prod"}, DryRun: true}
}
func quiet() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func runInstancesBody(ids ...string) string {
	items := ""
	for i, id := range ids {
		if i > 0 {
			items += ","
		}
		items += fmt.Sprintf(`{"instanceId":%q}`, id)
	}
	return fmt.Sprintf(`{"detail":{"eventName":"RunInstances","eventID":"evt-1","awsRegion":"us-east-1","recipientAccountId":"111111111111","userIdentity":{"type":"AssumedRole","accountId":"111111111111","arn":"arn:aws:sts::111111111111:assumed-role/Deployer/session-1","principalId":"AROA123:session-1","sessionContext":{"sessionName":"session-1"}},"requestParameters":{},"responseElements":{"instancesSet":{"items":[%s]}}}}`, items)
}

func TestRunInstancesMultipleDryRunAndApply(t *testing.T) {
	m := newMock()
	m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-1"})] = map[string]string{}
	m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-2"})] = map[string]string{}
	h := New(cfg(), m, quiet())
	res := h.ProcessBatch(context.Background(), []Message{{"m1", runInstancesBody("i-1", "i-2")}})
	if len(res.Failures) != 0 || res.DryRun != 1 {
		t.Fatalf("dryrun result: %+v", res)
	}
	if m.applies != 0 {
		t.Fatal("dry-run must not apply")
	}
	c2 := cfg()
	c2.DryRun = false
	h = New(c2, m, quiet())
	res = h.ProcessBatch(context.Background(), []Message{{"m1", runInstancesBody("i-1", "i-2")}})
	if len(res.Failures) != 0 || res.Applied != 1 {
		t.Fatalf("apply result: %+v", res)
	}
	if got := m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-1"})]; got["environment"] != "dev" || got["createdby"] != "session-1" || got["managedby"] != "tag-compliance" {
		t.Fatalf("tags: %v", got)
	}
}

func TestCreateVolumeAndRDS(t *testing.T) {
	m := newMock()
	m.tags[key("222222222222", "eu-west-1", Resource{KindEBS, "vol-1"})] = map[string]string{}
	m.tags[key("222222222222", "eu-west-1", Resource{KindRDS, "mydb"})] = map[string]string{"owner": "team-x"}
	c := cfg()
	c.DryRun = false
	h := New(c, m, quiet())
	vol := `{"detail":{"eventName":"CreateVolume","eventID":"e-v","awsRegion":"eu-west-1","recipientAccountId":"222222222222","userIdentity":{"type":"IAMUser","accountId":"222222222222","userName":"alice"},"requestParameters":{},"responseElements":{"volumeId":"vol-1"}}}`
	rds := `{"detail":{"eventName":"CreateDBInstance","eventID":"e-r","awsRegion":"eu-west-1","recipientAccountId":"222222222222","userIdentity":{"type":"IAMUser","accountId":"222222222222","userName":"alice"},"requestParameters":{},"responseElements":{"DBInstanceIdentifier":"mydb"}}}`
	res := h.ProcessBatch(context.Background(), []Message{{"mv", vol}, {"mr", rds}})
	if len(res.Failures) != 0 {
		t.Fatalf("failures: %+v", res)
	}
	if got := m.tags[key("222222222222", "eu-west-1", Resource{KindRDS, "mydb"})]; got["owner"] != "team-x" || got["environment"] != "prod" || got["createdby"] != "alice" {
		t.Fatalf("rds tags preserved+applied: %v", got)
	}
}

func TestPreserveConflictASGSkipMalformedMissingUnmapped(t *testing.T) {
	m := newMock()
	m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-9"})] = map[string]string{"environment": "qa", "custom": "keep"}
	c := cfg()
	c.DryRun = false
	h := New(c, m, quiet())
	res := h.ProcessBatch(context.Background(), []Message{{"m9", runInstancesBody("i-9")}})
	if len(res.Failures) != 0 {
		t.Fatalf("conflict should not fail: %+v", res)
	}
	got := m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-9"})]
	if got["environment"] != "qa" || got["custom"] != "keep" || got["managedby"] != "tag-compliance" {
		t.Fatalf("preserve conflict: %v", got)
	}
	// ASG skip
	asg := `{"detail":{"eventName":"RunInstances","eventID":"e-asg","awsRegion":"us-east-1","recipientAccountId":"111111111111","userIdentity":{"type":"IAMUser","userName":"svc"},"requestParameters":{"AutoScalingGroup":"asg-1"},"responseElements":{"instancesSet":{"items":[{"instanceId":"i-asg"}]}}}}`
	res = h.ProcessBatch(context.Background(), []Message{{"masg", asg}})
	if res.Skipped != 1 || len(res.Failures) != 0 {
		t.Fatalf("asg: %+v", res)
	}
	// malformed + missing resource + unmapped account
	res = h.ProcessBatch(context.Background(), []Message{{"bad", "{not json"}, {"miss", runInstancesBody("i-missing")}})
	if len(res.Failures) != 2 {
		t.Fatalf("expected 2 failures: %+v", res)
	}
}

func TestMixedSuccessAndFailurePartialBatch(t *testing.T) {
	m := newMock()
	m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-ok"})] = map[string]string{}
	c := cfg()
	c.DryRun = false
	h := New(c, m, quiet())
	res := h.ProcessBatch(context.Background(), []Message{{"ok", runInstancesBody("i-ok")}, {"bad", "garbage"}})
	if len(res.Failures) != 1 || res.Failures[0] != "bad" || res.Applied != 1 {
		t.Fatalf("partial: %+v", res)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	m := newMock()
	m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-dup"})] = map[string]string{}
	c := cfg()
	c.DryRun = false
	h := New(c, m, quiet())
	msgs := make([]Message, 10)
	for i := range msgs {
		msgs[i] = Message{fmt.Sprint(i), runInstancesBody("i-dup")}
	}
	res := h.ProcessBatch(context.Background(), msgs)
	if len(res.Failures) != 0 {
		t.Fatalf("dup failures: %+v", res)
	}
	if m.applies != 1 {
		t.Fatalf("expected exactly 1 apply for duplicate event, got %d", m.applies)
	}
}

func TestThrottlingRetry(t *testing.T) {
	m := newMock()
	m.throttle = 1
	m.tags[key("111111111111", "us-east-1", Resource{KindEC2, "i-t"})] = map[string]string{}
	c := cfg()
	c.DryRun = false
	h := New(c, m, quiet())
	res := h.ProcessBatch(context.Background(), []Message{{"mt", runInstancesBody("i-t")}})
	if len(res.Failures) != 0 || res.Applied != 1 {
		t.Fatalf("throttle retry: %+v", res)
	}
}

func TestCancellation(t *testing.T) {
	m := newMock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := cfg()
	h := New(c, m, quiet())
	res := h.ProcessBatch(ctx, []Message{{"mx", runInstancesBody("i-1")}})
	if len(res.Failures) == 0 {
		t.Fatal("cancelled context should produce failures")
	}
}

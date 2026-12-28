package handler_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tagcompliance/internal/handler"
	"github.com/example/tagcompliance/internal/tagging"
)

type fake struct {
	mu       sync.Mutex
	existing map[string]map[string]string
	tagCalls int
	failIDs  map[string]bool
	maxSeen  int
	cur      int
}

func (f *fake) FetchExisting(_ context.Context, _, _ string, rs []handler.Resource) (map[string]map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for _, r := range rs {
		if m, ok := f.existing[r.ID]; ok {
			cp := map[string]string{}
			for k, v := range m {
				cp[k] = v
			}
			out[r.ID] = cp
		}
	}
	return out, nil
}
func (f *fake) Tag(_ context.Context, _, _ string, rs []handler.Resource, _ []tagging.Tag) error {
	f.mu.Lock()
	f.cur++
	if f.cur > f.maxSeen {
		f.maxSeen = f.cur
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.cur--
		f.mu.Unlock()
	}()
	f.mu.Lock()
	f.tagCalls++
	f.mu.Unlock()
	for _, r := range rs {
		if f.failIDs[r.ID] {
			return context.DeadlineExceeded
		}
	}
	return nil
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sqsEvent(bodies ...string) events.SQSEvent {
	var recs []events.SQSMessage
	for i, b := range bodies {
		recs = append(recs, events.SQSMessage{MessageId: string(rune('A' + i)), Body: b})
	}
	return events.SQSEvent{Records: recs}
}

func cfg(dry bool) handler.Config {
	return handler.Config{DryRun: dry, ManagedBy: "tag-pipeline", AccountEnv: map[string]string{"111122223333": "dev", "444455556666": "prod"}, MaxConcurrency: 5}
}

func TestRunInstancesMultiAndDryRun(t *testing.T) {
	f := &fake{existing: map[string]map[string]string{"i-1": {}, "i-2": {}}}
	resp, err := handler.ProcessBatch(context.Background(), sqsEvent(loadFixture(t, "runinstances.json")), cfg(true), f, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 || f.tagCalls != 0 {
		t.Fatalf("dry-run should not tag: %+v calls=%d", resp, f.tagCalls)
	}
}

func TestMixedSuccessAndFailure(t *testing.T) {
	// One good event (volume) and one malformed body.
	f := &fake{existing: map[string]map[string]string{"vol-1": {}}}
	resp, err := handler.ProcessBatch(context.Background(), sqsEvent(loadFixture(t, "createvolume.json"), "{not json"), cfg(false), f, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "B" {
		t.Fatalf("expected only B to fail, got %+v", resp.BatchItemFailures)
	}
	if f.tagCalls != 1 {
		t.Fatalf("expected 1 tag call, got %d", f.tagCalls)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	body := loadFixture(t, "createvolume.json")
	f := &fake{existing: map[string]map[string]string{"vol-1": {}}}
	resp, err := handler.ProcessBatch(context.Background(), sqsEvent(body, body, body), cfg(false), f, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected failures %+v", resp.BatchItemFailures)
	}
	if f.tagCalls != 1 {
		t.Fatalf("dedup expected 1 tag call, got %d", f.tagCalls)
	}
}

func TestASGSkipAndCallerDerivation(t *testing.T) {
	// ASG fixture should be skipped (no tag call) even when not dry-run.
	f := &fake{existing: map[string]map[string]string{"i-asg": {}}}
	resp, _ := handler.ProcessBatch(context.Background(), sqsEvent(loadFixture(t, "runinstances_asg.json")), cfg(false), f, slog.Default())
	if len(resp.BatchItemFailures) != 0 || f.tagCalls != 0 {
		t.Fatalf("ASG skip failed: %+v calls=%d", resp, f.tagCalls)
	}
	// Caller derivation unit checks.
	ui := map[string]any{"type": "AssumedRole", "arn": "arn:aws:sts::111122223333:assumed-role/DeployRole/alice@example.com", "principalId": "AROA123:alice@example.com"}
	if got := tagging.CallerFromUserIdentity(ui); got != "alice@example.com" {
		t.Fatalf("caller=%q", got)
	}
}

func TestRDSAndMissingResource(t *testing.T) {
	f := &fake{existing: map[string]map[string]string{}} // missing => skip, no failure
	resp, err := handler.ProcessBatch(context.Background(), sqsEvent(loadFixture(t, "createdbinstance.json")), cfg(false), f, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 || f.tagCalls != 0 {
		t.Fatalf("missing resource should skip silently: %+v calls=%d", resp, f.tagCalls)
	}
}

func TestParseEnvelope(t *testing.T) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(loadFixture(t, "runinstances.json")), &raw); err != nil {
		t.Fatal(err)
	}
	item, err := handler.ParseSQSMessage(loadFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatal(err)
	}
	if item.AccountID != "111122223333" || item.Region != "us-east-1" || len(item.Resources) != 2 {
		t.Fatalf("bad parse: %+v", item)
	}
}

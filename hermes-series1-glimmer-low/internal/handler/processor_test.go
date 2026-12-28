package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tagcompliance/internal/config"
	"tagcompliance/internal/tagging"
)

type fakeTagger struct {
	mu       sync.Mutex
	tags     map[string]map[string]string // resourceID -> tags
	exists   map[string]bool
	setErr   error
	getErr   error
	setCalls map[string]int
	delay    time.Duration
	// fail first N SetTags with throttling
	throttleFirst int
}

func (f *fakeTagger) GetTags(_ context.Context, t tagging.Target) (map[string]string, bool, error) {
	if f.getErr != nil {
		return nil, false, f.getErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.exists[t.ResourceID] {
		return nil, false, nil
	}
	out := map[string]string{}
	for k, v := range f.tags[t.ResourceID] {
		out[k] = v
	}
	return out, true, nil
}

func (f *fakeTagger) SetTags(_ context.Context, t tagging.Target, tags map[string]string) error {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setCalls == nil {
		f.setCalls = map[string]int{}
	}
	f.setCalls[t.ResourceID]++
	if f.throttleFirst > 0 {
		f.throttleFirst--
		return errors.New("ThrottlingException: rate exceeded")
	}
	if f.setErr != nil {
		return f.setErr
	}
	if f.tags == nil {
		f.tags = map[string]map[string]string{}
	}
	if f.tags[t.ResourceID] == nil {
		f.tags[t.ResourceID] = map[string]string{}
	}
	for k, v := range tags {
		f.tags[t.ResourceID][k] = v
	}
	return nil
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func testCfg(dryRun bool) *config.Config {
	return &config.Config{
		DryRun: dryRun, ManagedBy: "tag-compliance", MaxConcurrency: 5, MaxRetries: 3, RetryBaseDelayMS: 1,
		AccountEnv: map[string]string{"111111111111": "dev", "222222222222": "qa", "333333333333": "prod"},
	}
}

func TestParseRunInstancesAssumedRole(t *testing.T) {
	pe, err := ParseEventBridgeMessage(readFixture(t, "runinstances.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pe.Targets) != 2 || pe.SourceAccount != "111111111111" || pe.Region != "us-east-1" {
		t.Fatalf("bad parse: %+v", pe)
	}
	if pe.CreatedBy != "deploy-user" {
		t.Fatalf("createdby=%q want deploy-user", pe.CreatedBy)
	}
}

func TestParseVolumeAndRDS(t *testing.T) {
	pe, _ := ParseEventBridgeMessage(readFixture(t, "createvolume.json"))
	if pe.CreatedBy != "alice" || pe.Targets[0].ResourceID != "vol-0abc123" {
		t.Fatalf("volume parse: %+v", pe)
	}
	pe, _ = ParseEventBridgeMessage(readFixture(t, "createdbinstance.json"))
	if pe.Targets[0].ResourceID != "mydb" || pe.Targets[0].Kind != "rds" {
		t.Fatalf("rds parse: %+v", pe)
	}
}

func TestASGSkip(t *testing.T) {
	pe, err := ParseEventBridgeMessage(readFixture(t, "asg_runinstances.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !pe.SkipASG {
		t.Fatal("expected SkipASG")
	}
}

func TestProcessDryRunDoesNotMutate(t *testing.T) {
	ft := &fakeTagger{exists: map[string]bool{"i-aaa111": true, "i-bbb222": true}, tags: map[string]map[string]string{}}
	p := NewProcessor(testCfg(true), func(string, string) (tagging.Tagger, error) { return ft, nil }, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	resp := p.Process(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "runinstances.json")}}})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %+v", resp.BatchItemFailures)
	}
	if len(ft.setCalls) != 0 {
		t.Fatalf("dry-run called SetTags: %v", ft.setCalls)
	}
}

func TestProcessAppliesTagsAndPreservesExisting(t *testing.T) {
	ft := &fakeTagger{
		exists: map[string]bool{"i-aaa111": true, "i-bbb222": true},
		tags: map[string]map[string]string{
			"i-aaa111": {"environment": "prod", "custom": "keep"}, // conflict vs dev: preserved
			"i-bbb222": {},
		},
	}
	p := NewProcessor(testCfg(false), func(string, string) (tagging.Tagger, error) { return ft, nil }, nil)
	resp := p.Process(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "runinstances.json")}}})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("failures: %+v", resp.BatchItemFailures)
	}
	if got := ft.tags["i-aaa111"]["environment"]; got != "prod" {
		t.Fatalf("existing env overwritten: %q", got)
	}
	if got := ft.tags["i-bbb222"]["environment"]; got != "dev" {
		t.Fatalf("i-bbb222 env=%q", got)
	}
	if got := ft.tags["i-bbb222"]["createdby"]; got != "deploy-user" {
		t.Fatalf("createdby=%q", got)
	}
	if got := ft.tags["i-bbb222"]["managedby"]; got != "tag-compliance" {
		t.Fatalf("managedby=%q", got)
	}
}

func TestMissingResourceSkipped(t *testing.T) {
	ft := &fakeTagger{exists: map[string]bool{}} // nothing exists
	p := NewProcessor(testCfg(false), func(string, string) (tagging.Tagger, error) { return ft, nil }, nil)
	resp := p.Process(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "createvolume.json")}}})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("missing resource should not fail batch item: %+v", resp.BatchItemFailures)
	}
}

func TestMalformedAndPartialFailures(t *testing.T) {
	ft := &fakeTagger{exists: map[string]bool{"i-aaa111": true, "i-bbb222": true}, tags: map[string]map[string]string{}}
	p := NewProcessor(testCfg(false), func(string, string) (tagging.Tagger, error) { return ft, nil }, nil)
	resp := p.Process(context.Background(), SQSEvent{Records: []SQSRecord{
		{MessageID: "good", Body: readFixture(t, "runinstances.json")},
		{MessageID: "bad", Body: "{not json"},
		{MessageID: "unmapped", Body: strings.Replace(readFixture(t, "createvolume.json"), "222222222222", "999999999999", -1)},
	}})
	if len(resp.BatchItemFailures) != 2 {
		t.Fatalf("want 2 failures (malformed, unmapped), got %+v", resp.BatchItemFailures)
	}
}

func TestThrottlingRetries(t *testing.T) {
	ft := &fakeTagger{exists: map[string]bool{"vol-0abc123": true}, tags: map[string]map[string]string{}, throttleFirst: 2}
	p := NewProcessor(testCfg(false), func(string, string) (tagging.Tagger, error) { return ft, nil }, nil)
	resp := p.Process(context.Background(), SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "createvolume.json")}}})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("throttled then succeeded expected, got %+v", resp.BatchItemFailures)
	}
	if ft.setCalls["vol-0abc123"] != 3 {
		t.Fatalf("setCalls=%v want 3 attempts", ft.setCalls)
	}
}

func TestConcurrentDuplicateDelivery(t *testing.T) {
	ft := &fakeTagger{exists: map[string]bool{"i-aaa111": true, "i-bbb222": true}, tags: map[string]map[string]string{}, delay: 20 * time.Millisecond}
	p := NewProcessor(testCfg(false), func(string, string) (tagging.Tagger, error) { return ft, nil }, nil)
	body := readFixture(t, "runinstances.json")
	var recs []SQSRecord
	for i := 0; i < 8; i++ {
		recs = append(recs, SQSRecord{MessageID: fmt.Sprintf("m%d", i), Body: body})
	}
	resp := p.Process(context.Background(), SQSEvent{Records: recs})
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("duplicate batch failures: %+v", resp.BatchItemFailures)
	}
	if ft.setCalls["i-aaa111"] != 1 || ft.setCalls["i-bbb222"] != 1 {
		t.Fatalf("dedup failed, setCalls=%v", ft.setCalls)
	}
	if ft.tags["i-aaa111"]["environment"] != "dev" {
		t.Fatalf("tags not applied: %v", ft.tags["i-aaa111"])
	}
}

func TestCancellationRespected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ft := &fakeTagger{exists: map[string]bool{"i-aaa111": true}, tags: map[string]map[string]string{}}
	p := NewProcessor(testCfg(false), func(string, string) (tagging.Tagger, error) { return ft, nil }, nil)
	resp := p.Process(ctx, SQSEvent{Records: []SQSRecord{{MessageID: "m1", Body: readFixture(t, "runinstances.json")}}})
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("cancelled context should fail item, got %+v", resp.BatchItemFailures)
	}
}

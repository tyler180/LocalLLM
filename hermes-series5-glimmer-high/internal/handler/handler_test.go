package handler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	lambdaevents "github.com/aws/aws-lambda-go/events"

	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/tagging"
)

// Reuse the fake tagger pattern locally (handler tests only need apply
// counting, throttling and concurrency tracking).
type handlerFakeTagger struct {
	mu            sync.Mutex
	existing      map[string]map[string]string
	applyErr      map[string]error
	applyCount    int
	current       int
	maxConcurrent int
	delay         time.Duration
}

type handlerCodeErr struct{ code string }

func (e handlerCodeErr) Error() string     { return e.code }
func (e handlerCodeErr) ErrorCode() string { return e.code }

func (f *handlerFakeTagger) GetExistingTags(_ context.Context, ref events.ResourceRef) (map[string]string, error) {
	f.mu.Lock()
	f.current++
	if f.current > f.maxConcurrent {
		f.maxConcurrent = f.current
	}
	f.mu.Unlock()
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current--
	if err, ok := f.applyErr[ref.ID]; ok && strings.HasPrefix(err.Error(), "get:") {
		return nil, handlerCodeErr{strings.TrimPrefix(err.Error(), "get:")}
	}
	return map[string]string{}, nil
}

func (f *handlerFakeTagger) ApplyTags(_ context.Context, ref events.ResourceRef, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.applyErr[ref.ID]; ok && !strings.HasPrefix(err.Error(), "get:") {
		return err
	}
	f.applyCount++
	return nil
}

func (f *handlerFakeTagger) IsAutoScalingManaged(_ context.Context, _ events.ResourceRef) (bool, error) {
	return false, nil
}

type handlerFakeFactory struct{ tagger *handlerFakeTagger }

func (f handlerFakeFactory) TaggerFor(_ context.Context, _, _ string) (tagging.ResourceTagger, error) {
	return f.tagger, nil
}

func handlerConfig(maxConc int) config.Config {
	return config.Config{
		DryRun:         false,
		ManagedBy:      "tag-compliance",
		MaxConcurrency: maxConc,
		AccountEnvironments: map[string]string{
			"111122223333": "dev", "222233334444": "qa",
		},
		CrossAccountRoles: map[string]string{
			"111122223333": "arn:aws:iam::111122223333:role/TagComplianceRole",
			"222233334444": "arn:aws:iam::222233334444:role/TagComplianceRole",
		},
	}
}

func fixtureBody(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(b)
}

func sqsEvent(bodies ...string) lambdaevents.SQSEvent {
	var recs []lambdaevents.SQSMessage
	for i, b := range bodies {
		recs = append(recs, lambdaevents.SQSMessage{MessageId: string(rune('a' + i)), Body: b})
	}
	return lambdaevents.SQSEvent{Records: recs}
}

func TestHandlerMixedSuccessAndFailure(t *testing.T) {
	// Record a: good EC2 event. Record b: EBS event whose ApplyTags throttles.
	// Record c: malformed. Only b should be reported as a batch-item failure.
	ft := &handlerFakeTagger{
		existing: map[string]map[string]string{},
		applyErr: map[string]error{"vol-0abc123": handlerCodeErr{"ThrottlingException"}},
	}
	p := tagging.NewProcessor(handlerConfig(5), handlerFakeFactory{ft}, nil)
	h := New(handlerConfig(5), p, nil)
	resp, err := h.Handle(context.Background(), sqsEvent(
		fixtureBody(t, "ec2_run_instances_multi.json"),
		fixtureBody(t, "ebs_create_volume.json"),
		"not json at all",
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "b" {
		t.Fatalf("batch failures = %+v, want only b", resp.BatchItemFailures)
	}
	if ft.applyCount != 2 { // two EC2 instances tagged; EBS failed before counting
		t.Fatalf("applyCount = %d, want 2", ft.applyCount)
	}
}

func TestHandlerDuplicateDeliveryProcessedOnce(t *testing.T) {
	ft := &handlerFakeTagger{existing: map[string]map[string]string{}}
	p := tagging.NewProcessor(handlerConfig(5), handlerFakeFactory{ft}, nil)
	h := New(handlerConfig(5), p, nil)
	body := fixtureBody(t, "ec2_run_instances_multi.json")
	resp, err := h.Handle(context.Background(), sqsEvent(body, body, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("duplicates must not fail: %+v", resp.BatchItemFailures)
	}
	if ft.applyCount != 2 { // first delivery only: 2 instances
		t.Fatalf("applyCount = %d, want 2 (duplicates consumed)", ft.applyCount)
	}
}

func TestHandlerConcurrencyBoundedToFive(t *testing.T) {
	// 10 distinct EC2 events, each with a single instance, slow tagger.
	ft := &handlerFakeTagger{existing: map[string]map[string]string{}, delay: 30 * time.Millisecond}
	p := tagging.NewProcessor(handlerConfig(5), handlerFakeFactory{ft}, nil)
	h := New(handlerConfig(5), p, nil)
	var bodies []string
	for i := 0; i < 10; i++ {
		// Distinct eventID + instance so dedup / fake maps don't collapse them.
		b := strings.ReplaceAll(fixtureBody(t, "ec2_run_instances_multi.json"), "i-0aaa111", "i-uniq")
		b = strings.ReplaceAll(b, "i-0bbb222", "i-uniq")
		// Replace eventID uniquely.
		b = strings.Replace(b, "11111111-1111-4111-8111-111111111111", "evt-"+string(rune('0'+i)), 1)
		bodies = append(bodies, b)
	}
	if _, err := h.Handle(context.Background(), sqsEvent(bodies...)); err != nil {
		t.Fatal(err)
	}
	if ft.maxConcurrent > 5 {
		t.Fatalf("concurrency exceeded bound: maxConcurrent=%d", ft.maxConcurrent)
	}
	if ft.maxConcurrent < 2 {
		t.Fatalf("expected parallel processing, maxConcurrent=%d", ft.maxConcurrent)
	}
}

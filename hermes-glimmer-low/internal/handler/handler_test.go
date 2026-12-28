package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/example/tag-compliance-pipeline/internal/tagging"
)

type fakeTagger2 struct {
	mu         sync.Mutex
	infos      map[string]tagging.ResourceInfo
	failIDs    map[string]bool
	applyCalls int
}

func (f *fakeTagger2) Describe(_ context.Context, k tagging.Kind, id string) (tagging.ResourceInfo, error) {
	if v, ok := f.infos[string(k)+"/"+id]; ok {
		return v, nil
	}
	return tagging.ResourceInfo{}, tagging.ErrNotFound
}
func (f *fakeTagger2) Apply(_ context.Context, _ tagging.Kind, id string, _ map[string]string) error {
	f.mu.Lock()
	f.applyCalls++
	f.mu.Unlock()
	if f.failIDs[id] {
		return errors.New("boom")
	}
	return nil
}

func TestMixedBatchPartialFailureAndConcurrentDuplicates(t *testing.T) {
	ft := &fakeTagger2{infos: map[string]tagging.ResourceInfo{
		"ec2/i-good": {Tags: map[string]string{}},
		"ec2/i-bad":  {Tags: map[string]string{}},
	}, failIDs: map[string]bool{"i-bad": true}}
	cfg := tagging.Config{AccountEnvironments: map[string]string{"111111111111": "dev"}, ManagedBy: "tag-pipeline", Concurrency: 5, MaxRetries: 1}
	h := &Handler{Proc: tagging.NewProcessor(cfg, ft, nil, nil)}
	goodBody := strings.ReplaceAll(taggingTestRunInstances(), "i-1", "i-good")
	badBody := strings.ReplaceAll(taggingTestRunInstances(), "i-1", "i-bad")
	batch := events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "m-good", Body: goodBody},
		{MessageId: "m-bad", Body: badBody},
		{MessageId: "m-dup", Body: goodBody}, // same eventID as m-good -> duplicate, no failure
		{MessageId: "m-malformed", Body: "{bad"},
	}}
	resp, err := h.Handle(context.Background(), batch)
	if err != nil {
		t.Fatal(err)
	}
	failed := map[string]bool{}
	for _, f := range resp.BatchItemFailures {
		failed[f.ItemIdentifier] = true
	}
	if !failed["m-bad"] {
		t.Fatalf("bad must fail: %+v", resp)
	}
	if failed["m-good"] || failed["m-dup"] || failed["m-malformed"] {
		t.Fatalf("only m-bad should fail: %+v", resp)
	}
}

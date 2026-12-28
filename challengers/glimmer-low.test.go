package handler

import (
	"context"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/example/tag-compliance-pipeline/internal/tagging"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{ *fakeTagger2 }

func (f *probeWriter) Apply(ctx context.Context, k tagging.Kind, id string, tags map[string]string) error {
	defer trackWrite()()
	return f.fakeTagger2.Apply(ctx, k, id, tags)
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	ft := &probeWriter{&fakeTagger2{infos: map[string]tagging.ResourceInfo{}}}
	cfg := tagging.Config{AccountEnvironments: map[string]string{"111111111111": "dev"}, ManagedBy: "tag-pipeline", Concurrency: 5, MaxRetries: 1}
	h := &Handler{Proc: tagging.NewProcessor(cfg, ft, nil, nil)}
	var b events.SQSEvent
	for i := 0; i < 5; i++ {
		a, z := fmt.Sprintf("i-%017d", 2*i+1), fmt.Sprintf("i-%017d", 2*i+2)
		for _, id := range []string{a, z} {
			ft.infos["ec2/"+id] = tagging.ResourceInfo{Tags: map[string]string{}}
		}
		body := strings.ReplaceAll(taggingTestRunInstances(), "evt-111111111111-1", fmt.Sprintf("event%d", i))
		body = strings.ReplaceAll(body, "i-1", a+"\"},{\"instanceId\":\""+z)
		b.Records = append(b.Records, events.SQSMessage{MessageId: fmt.Sprint(i), Body: body})
	}
	if resp, err := h.Handle(context.Background(), b); err != nil || len(resp.BatchItemFailures) > 0 {
		t.Fatal(resp, err)
	}
}

var liveWrites, peakWrites, totalWrites atomic.Int32

func trackWrite() func() {
	totalWrites.Add(1)
	x := liveWrites.Add(1)
	for m := peakWrites.Load(); x > m && !peakWrites.CompareAndSwap(m, x); m = peakWrites.Load() {
	}
	time.Sleep(80 * time.Millisecond)
	return func() { liveWrites.Add(-1) }
}
func checkLimit(t *testing.T) {
	t.Helper()
	defer peakWrites.Store(0)
	defer totalWrites.Store(0)
	t.Logf("peak=%d total=%d", peakWrites.Load(), totalWrites.Load())
	if peakWrites.Load() > 5 || totalWrites.Load() != 10 {
		t.Error("expected 10 writes and at most 5 in flight")
	}
}

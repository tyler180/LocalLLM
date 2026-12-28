package handler

import (
	"context"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/model"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{}

func (p probeWriter) GetTags(context.Context, model.Resource) (map[string]string, error) {
	return map[string]string{"managedby": "pipeline"}, nil
}
func (p probeWriter) Tag(context.Context, model.Resource, map[string]string) error {
	defer trackWrite()()
	return nil
}
func TestCrossMessageLimit(t *testing.T) {
	cfg := config.Default()
	cfg.Environments = map[string]string{"111111111111": "dev"}
	cfg.DryRun = os.Getenv("CHECK_DRY") == "1"
	if !cfg.DryRun {
		defer checkLimit(t)
	} else {
		defer func() {
			t.Logf("dry run total writes=%d", totalWrites.Load())
			if totalWrites.Load() != 0 {
				t.Error("dry run wrote tags")
			}
			totalWrites.Store(0)
			peakWrites.Store(0)
		}()
	}
	h := New(cfg, probeWriter{})
	var b events.SQSEvent
	for i := 0; i < 5; i++ {
		b.Records = append(b.Records, events.SQSMessage{MessageId: fmt.Sprint(i), Body: multiBody(t, i)})
	}
	if r, err := h.HandleSQS(context.Background(), b); err != nil || len(r.BatchItemFailures) > 0 {
		t.Fatal(r, err)
	}
}
func multiBody(t *testing.T, i int) string {
	base, err := os.ReadFile(os.Getenv("BENCH_FIXTURE"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer("evt-ec2-multi-001", fmt.Sprintf("event%d", i), "eb-11111111-2222-3333-4444-555555555555", fmt.Sprintf("ev%d", i), "i-0aaa1111111111111", fmt.Sprintf("i-%017d", 2*i+1), "i-0bbb2222222222222", fmt.Sprintf("i-%017d", 2*i+2)).Replace(string(base))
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

package compliance

import (
	"context"
	"fmt"
	"github.com/tylermclean/tag-compliance/internal/model"
	"github.com/tylermclean/tag-compliance/internal/policy"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{}

func (probeWriter) Lookup(context.Context, model.ResourceRef) (map[string]string, bool, error) {
	return map[string]string{}, false, nil
}
func (probeWriter) Tag(context.Context, model.ResourceRef, map[string]string) error {
	defer trackWrite()()
	return nil
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	cfg := policy.New()
	cfg.EnvByAccount["111111111111"] = "dev"
	h := NewBatchHandler(New(cfg, probeWriter{}, false), 5)
	var b []Message
	for i := 0; i < 5; i++ {
		b = append(b, Message{MessageID: fmt.Sprint(i), Body: multiBody(t, i)})
	}
	if failures := h.Handle(context.Background(), b); len(failures) > 0 {
		t.Fatal(failures)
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

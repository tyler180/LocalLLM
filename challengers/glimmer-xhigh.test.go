package processor

import (
	"context"
	"fmt"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/eventparse"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{}

func (f probeWriter) GetTags(context.Context, string, string, eventparse.Resource) (map[string]string, error) {
	return map[string]string{}, nil
}
func (f probeWriter) ApplyTags(context.Context, string, string, eventparse.Resource, map[string]string) error {
	defer trackWrite()()
	return nil
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	cfg := config.Config{AccountEnvironments: map[string]string{"111111111111": "dev"}, CentralAccountID: "111111111111", ManagedBy: "pipeline", MaxConcurrency: 5, MaxAttempts: 2}
	h := New(&cfg, probeWriter{}, nil)
	base, err := os.ReadFile("../../fixtures/ec2_run_instances_multi.json")
	if err != nil {
		t.Fatal(err)
	}
	var b []Record
	for i := 0; i < 5; i++ {
		body := strings.NewReplacer("ec2-multi-0001", fmt.Sprintf("event%d", i), "i-0aaa1111111111111", fmt.Sprintf("i-%017d", 2*i+1), "i-0bbb2222222222222", fmt.Sprintf("i-%017d", 2*i+2)).Replace(string(base))
		b = append(b, Record{MessageID: fmt.Sprint(i), Body: body})
	}
	if resp, _ := h.ProcessBatch(context.Background(), b); len(resp) > 0 {
		t.Fatal(resp)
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

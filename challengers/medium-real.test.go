package processor_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"tagpipeline/internal/eventparse"
	"tagpipeline/internal/processor"
	"testing"
	"time"
)

type probeWriter struct{ *fakeClient }

func (f *probeWriter) ApplyTags(c context.Context, k eventparse.ResourceKind, id string, tags map[string]string) error {
	defer trackWrite()()
	return f.fakeClient.ApplyTags(c, k, id, tags)
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	p := &probeWriter{newFake()}
	h := processor.New(testConfig(false), func(context.Context, string, string) (processor.ResourceClient, error) { return p, nil }, slog.Default())
	var b []processor.Message
	for i := 0; i < 5; i++ {
		body := strings.NewReplacer("evt-run-001", fmt.Sprintf("event%d", i), "i-0aaa1111", fmt.Sprintf("i-%017d", 2*i+1), "i-0aaa2222", fmt.Sprintf("i-%017d", 2*i+2)).Replace(loadFixture(t, "run_instances_assumed_role.json"))
		body = strings.ReplaceAll(body, "\"eventSource\":\"aws.ec2\"", "\"eventSource\":\"ec2.amazonaws.com\"")
		b = append(b, processor.Message{MessageID: fmt.Sprint(i), Body: body})
	}
	if failures := h.ProcessBatch(context.Background(), b); len(failures) > 0 {
		t.Fatal(failures)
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

package pipeline

import (
	"context"
	"fmt"
	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{ *awsapi.FakeTagAPI }

func (f probeWriter) ApplyTags(c context.Context, r awsapi.ResourceRef, v []awsapi.TagMutation) error {
	defer trackWrite()()
	return f.FakeTagAPI.ApplyTags(c, r, v)
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	f := probeWriter{awsapi.NewFakeTagAPI()}
	p, err := New(testConfig(t), Options{Logger: quietLogger(), ClientFactory: func(context.Context, string, string) (awsapi.TagAPI, error) { return f, nil }})
	if err != nil {
		t.Fatal(err)
	}
	var b []BatchMessage
	for i := 0; i < 5; i++ {
		s := strings.NewReplacer("ev-8f6c57d4-1c1e-4b6e-9a3f-1f2e3d4c5b6a", fmt.Sprintf("ev%d", i), "a1b2c3d4-0000-0000-0000-000000000001", fmt.Sprintf("eb%d", i), "i-0aaaa11111111111a", fmt.Sprintf("i-%017d", 2*i+1), "i-0bbbb22222222222b", fmt.Sprintf("i-%017d", 2*i+2)).Replace(fixture(t, "runinstances-multi.json"))
		b = append(b, BatchMessage{MessageID: fmt.Sprint(i), Body: s})
	}
	p.ProcessBatch(context.Background(), b)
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

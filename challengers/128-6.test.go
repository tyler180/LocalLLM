package processor_test

import (
	"context"
	"fmt"
	"github.com/example/tag-compliance-pipeline/internal/awsx"
	"github.com/example/tag-compliance-pipeline/internal/processor"
	"github.com/example/tag-compliance-pipeline/internal/tags"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{ *fakeTagger }

func (f probeWriter) ApplyTags(c context.Context, r awsx.ResourceRef, v []tags.Tag) error {
	defer trackWrite()()
	return f.fakeTagger.ApplyTags(c, r, v)
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	p, f, tag := newTestProcessor(t, testConfig())
	f.tagger = probeWriter{tag}
	var b []processor.SQSMessage
	for i := 0; i < 5; i++ {
		s := readFixture(t, "run_instances_multi.json")
		s = s[:strings.Index(s, "i-0a1b2c3d4e5f60003")]
		s = s[:strings.LastIndex(s, ",")] + readFixture(t, "run_instances_multi.json")[strings.Index(readFixture(t, "run_instances_multi.json"), "i-0a1b2c3d4e5f60003")+len("i-0a1b2c3d4e5f60003\" }"):]
		s = strings.NewReplacer("evt-0002-multi", fmt.Sprintf("ev%d", i), "i-0a1b2c3d4e5f60001", fmt.Sprintf("i-%017d", 2*i+1), "i-0a1b2c3d4e5f60002", fmt.Sprintf("i-%017d", 2*i+2)).Replace(s)
		b = append(b, msg(fmt.Sprint(i), s))
	}
	if r := p.HandleBatch(context.Background(), batchOf(b...)); len(r.Failures) > 0 {
		t.Fatal(r.Failures)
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

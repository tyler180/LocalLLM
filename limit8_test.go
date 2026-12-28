package pipeline

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestCrossMessageLimit(t *testing.T) {
	fc := newFake()
	fc.applyHold = make(chan struct{})
	cfg := testCfg(t)
	cfg.MaxConcurrency = 5
	cfg.DryRun = false
	h, _ := newHandler(t, cfg, fc)
	var ids []string
	var bodies [][]byte
	for i := 0; i < 5; i++ {
		ids = append(ids, fmt.Sprintf("m%d", i))
		bodies = append(bodies, runInstancesBody(fmt.Sprintf("e%d", i), fmt.Sprintf("i-%da", i), fmt.Sprintf("i-%db", i)))
	}
	done := make(chan []MessageResult, 1)
	go func() { done <- h.ProcessBatch(context.Background(), ids, bodies) }()
	time.Sleep(250 * time.Millisecond)
	close(fc.applyHold)
	results := <-done
	t.Logf("peak concurrent ApplyTags calls = %d", fc.maxSeen.Load())
	if fc.maxSeen.Load() > 5 {
		t.Error("exceeded 5")
	}
	if len(fc.applied) != 10 {
		t.Errorf("got %d distinct resources", len(fc.applied))
	}
	for _, r := range results {
		if r.Status != StatusProcessed {
			t.Errorf("unexpected status: %+v", r)
		}
	}
}

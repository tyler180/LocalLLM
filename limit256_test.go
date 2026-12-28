package processor

import (
	"context"
	"example.com/tag-compliance-pipeline/internal/awsclient"
	"example.com/tag-compliance-pipeline/internal/compliance"
	"example.com/tag-compliance-pipeline/internal/events"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probe256 struct {
	*awsclient.FakeTagAPIClient
	active, peak, calls atomic.Int32
}

func (p *probe256) EnsureTags(ctx context.Context, a, r string, k awsclient.ResourceKind, id string, tags map[string]string) ([]events.Tag, error) {
	p.calls.Add(1)
	cur := p.active.Add(1)
	defer p.active.Add(-1)
	for m := p.peak.Load(); cur > m && !p.peak.CompareAndSwap(m, cur); m = p.peak.Load() {
	}
	time.Sleep(100 * time.Millisecond)
	return p.FakeTagAPIClient.EnsureTags(ctx, a, r, k, id, tags)
}
func TestCrossMessageLimit(t *testing.T) {
	p := &probe256{FakeTagAPIClient: awsclient.NewFakeTagAPIClient()}
	cfg := testConfig(false)
	h := New(cfg, compliance.NewEngine(cfg, p, nil))
	var records []SQSRecord
	for i := 0; i < 5; i++ {
		b := strings.ReplaceAll(loadFixture(t, "runinstances_multi.json"), "ev-runinstances-multi-0001", fmt.Sprintf("event%d", i))
		for j, old := range []string{"i-0abc111122223333a", "i-0abc111122223333b"} {
			id := fmt.Sprintf("i-%017d", 2*i+j+1)
			p.Seed("111122223333", awsclient.KindEC2, id, nil)
			b = strings.ReplaceAll(b, old, id)
		}
		records = append(records, record(fmt.Sprintf("m%d", i), b))
	}
	resp, err := h.HandleBatch(context.Background(), records)
	t.Logf("peak=%d total=%d", p.peak.Load(), p.calls.Load())
	if err != nil || len(resp.BatchItemFailures) > 0 || p.peak.Load() > 5 || p.calls.Load() != 10 {
		t.Fatalf("unexpected result %v %v", resp, err)
	}
}

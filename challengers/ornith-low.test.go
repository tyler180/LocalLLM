package processor

import (
	"context"
	"fmt"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/ctevent"
	"github.com/example/tag-compliance/internal/tagger"
	"github.com/example/tag-compliance/internal/taggertest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{ *taggertest.Fake }

func (p probeWriter) TagResources(c context.Context, r tagger.TagResourcesRequest) (tagger.TagResourcesResult, error) {
	defer trackWrite()()
	return p.Fake.TagResources(c, r)
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	cfg := config.Config{Concurrency: 5, Accounts: map[string]config.AccountSpec{"111111111111": {Environment: "dev", ManagedBy: "pipeline"}}, DefaultManagedBy: "pipeline"}
	fake := probeWriter{taggertest.NewFake()}
	p := New(&cfg, func(context.Context, string, string) (tagger.Tagger, error) { return fake, nil }, nil)
	base, err := os.ReadFile("../../fixtures/ec2-run-instances-assumed-role.json")
	if err != nil {
		t.Fatal(err)
	}
	var b []Record
	for i := 0; i < 5; i++ {
		body := strings.NewReplacer("ec2-runinstances-0001", fmt.Sprintf("event%d", i), "i-0aaaa11111111111", fmt.Sprintf("i-%017d", 2*i+1), "i-0bbbb22222222222", fmt.Sprintf("i-%017d", 2*i+2)).Replace(string(base))
		ev, err := ctevent.Parse([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, Record{MessageID: fmt.Sprint(i), Event: ev})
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

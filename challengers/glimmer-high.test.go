package handler

import (
	"context"
	"example.com/tagcompliance/internal/config"
	"example.com/tagcompliance/internal/event"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeWriter struct{}

func (f probeWriter) TaggerFor(context.Context, string, string) (Tagger, error) { return f, nil }
func (f probeWriter) Inspect(context.Context, event.ResourceRef) (map[string]string, bool, error) {
	return nil, false, nil
}
func (f probeWriter) Apply(context.Context, event.ResourceRef, map[string]string) error {
	defer trackWrite()()
	return nil
}
func TestCrossMessageLimit(t *testing.T) {
	defer checkLimit(t)
	cfg := config.Config{AccountEnvironments: map[string]string{"111111111111": "dev"}, AllowedRoles: map[string][]string{"111111111111": {"arn:aws:iam::111111111111:role/tagger"}}, ManagedBy: "pipeline", MaxConcurrency: 5, MaxAttempts: 2}
	h := New(cfg, probeWriter{}, nil)
	base, err := os.ReadFile("../../testdata/ec2_run_instances_multi.json")
	if err != nil {
		t.Fatal(err)
	}
	var b []events.SQSMessage
	for i := 0; i < 5; i++ {
		body := strings.NewReplacer("evt-ec2-multi-001", fmt.Sprintf("event%d", i), "eb-11111111-2222-3333-4444-555555555555", fmt.Sprintf("ev%d", i), "i-0aaa1111111111111", fmt.Sprintf("i-%017d", 2*i+1), "i-0bbb2222222222222", fmt.Sprintf("i-%017d", 2*i+2)).Replace(string(base))
		b = append(b, events.SQSMessage{MessageId: fmt.Sprint(i), Body: body})
	}
	if resp, err := h.Process(context.Background(), b); err != nil || len(resp.BatchItemFailures) > 0 {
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

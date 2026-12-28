package pipeline

import (
	"context"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type observedEC2 struct {
	EC2API
	active, peak, calls atomic.Int32
}

func (p *observedEC2) CreateTags(ctx context.Context, in *ec2.CreateTagsInput, opts ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	p.calls.Add(1)
	cur := p.active.Add(1)
	defer p.active.Add(-1)
	for m := p.peak.Load(); cur > m && !p.peak.CompareAndSwap(m, cur); m = p.peak.Load() {
	}
	time.Sleep(100 * time.Millisecond)
	return p.EC2API.CreateTags(ctx, in, opts...)
}
func TestCrossMessageLimit(t *testing.T) {
	provider := newFakeProvider()
	probe := &observedEC2{EC2API: provider.ec2}
	provider.ec2Override = probe
	cfg := testConfig()
	cfg.DryRun = false
	cfg.MaxConcurrency = 5
	h, err := New(Deps{Config: cfg, Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	var records []events.SQSMessage
	base := string(readFixture(t, "run_instances.json"))
	for i := 0; i < 5; i++ {
		b := strings.ReplaceAll(base, "eb-11111111-2222-3333-4444-555555555555", fmt.Sprintf("eb-%08d-0000-0000-0000-000000000000", i))
		for j, old := range []string{"i-0aaa1111bbbb22222", "i-0cccc3333dddd44444"} {
			id := fmt.Sprintf("i-%017d", 2*i+j+1)
			provider.ec2.instances[id] = map[string]string{}
			b = strings.ReplaceAll(b, old, id)
		}
		records = append(records, sqsRecord(fmt.Sprintf("m%d", i), b))
	}
	resp, err := h.HandleSQS(context.Background(), events.SQSEvent{Records: records})
	t.Logf("peak concurrent CreateTags calls = %d, total = %d", probe.peak.Load(), probe.calls.Load())
	if err != nil || len(resp.BatchItemFailures) > 0 || probe.peak.Load() > 5 || probe.calls.Load() != 10 {
		t.Fatalf("unexpected result %v %v", resp, err)
	}
}

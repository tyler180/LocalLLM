package handler

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance/internal/awsclient"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/pipeline"
)

func testHandler(t *testing.T, dryRun bool) (*SQSHandler, *awsclient.FakeAccountResolver) {
	t.Helper()
	t.Setenv("ACCOUNT_ENV_MAP", `{"111111111111":"prod"}`)
	t.Setenv("MANAGED_BY", "platform-team")
	t.Setenv("DRY_RUN", map[bool]string{true: "true", false: "false"}[dryRun])
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	resolver := awsclient.NewFakeAccountResolver("111111111111")
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	proc := pipeline.New(cfg, resolver, logger)
	return NewSQSHandler(proc), resolver
}

const validBody = `{"id":"evt-h-1","account":"111111111111","region":"us-east-1","detail":{"eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/x"},"responseElements":{"volumeId":"vol-h1"},"requestID":"rh1"}}`

func TestHandlerReportsPartialBatchFailures(t *testing.T) {
	h, _ := testHandler(t, false)
	event := events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "good", Body: validBody},
		{MessageId: "bad", Body: `{not json`},
		{MessageId: "also-good", Body: validBody},
	}}
	// The two "good" messages share an event id, so one is a duplicate.
	resp, err := h.Handle(context.Background(), event)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	// Malformed is non-retryable -> acknowledged, not a batch failure.
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures = %+v, want none (malformed is non-retryable)", resp.BatchItemFailures)
	}
}

func TestHandlerRetryableProducesBatchItemFailure(t *testing.T) {
	h, resolver := testHandler(t, false)
	// Force a permanent resolution error by using an unmapped account: the
	// pipeline marks it retryable, which must surface as a batch item failure.
	event := events.SQSEvent{Records: []events.SQSMessage{
		{MessageId: "unmapped", Body: `{"id":"e","account":"999999999999","region":"us-east-1","detail":{"eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::999999999999:user/x"},"responseElements":{"volumeId":"v"},"requestID":"r"}}`},
	}}
	resp, err := h.Handle(context.Background(), event)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "unmapped" {
		t.Errorf("BatchItemFailures = %+v, want [unmapped]", resp.BatchItemFailures)
	}
	_ = resolver
}

func TestHandlerEmptyBatch(t *testing.T) {
	h, _ := testHandler(t, true)
	resp, err := h.Handle(context.Background(), events.SQSEvent{})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures = %+v, want none", resp.BatchItemFailures)
	}
}

package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"tagenforcer/internal/awsapi"
	"tagenforcer/internal/config"
	"tagenforcer/internal/pipeline"
)

// fakeProcessorClient is not needed here: we test the handler's translation
// of pipeline outcomes into partial batch failures using a stub processor
// via the real pipeline with fake clients would couple packages; instead we
// exercise Handle end-to-end with a pipeline built on a minimal stub through
// an injected Processor-like seam.

type stubClients struct{}

func (stubClients) For(accountID, region string) (awsapi.TagClient, error) {
	return stubTagClient{}, nil
}

type stubTagClient struct{}

func (stubTagClient) DescribeTags(ctx context.Context, id string) (map[string]string, bool, error) {
	return map[string]string{}, true, nil
}
func (stubTagClient) ApplyTags(ctx context.Context, id string, tags map[string]string) error {
	if id == "vol-bad" {
		return errors.New("Throttling: slow down")
	}
	return nil
}

func testHandler(t *testing.T) *Handler {
	t.Helper()
	cfg, err := config.LoadFromEnv(func(k string) string {
		switch k {
		case "TAGPIPE_DRY_RUN":
			return "false"
		case "TAGPIPE_ACCOUNT_ENV_JSON":
			return `{"222222222222":"qa"}`
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	proc := pipeline.New(cfg, stubClients{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return New(cfg, proc, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func sqsEvent(bodies ...string) events.SQSEvent {
	var recs []events.SQSMessage
	for i, b := range bodies {
		recs = append(recs, events.SQSMessage{MessageId: string(rune('a' + i)), Body: b})
	}
	return events.SQSEvent{Records: recs}
}

func volumeBody(id, account string) string {
	return `{"id":"` + id + `","detail-type":"AWS API Call via CloudTrail","region":"eu-west-1","detail":{"eventName":"CreateVolume","awsRegion":"eu-west-1","userIdentity":{"userName":"ci-bot","type":"IAMUser"},"responseElements":{"volumeId":"` + account + `"},"recipientAccountId":"222222222222"}}`
}

func TestHandlePartialBatchFailures(t *testing.T) {
	h := testHandler(t)
	good := volumeBody("v1", "vol-good1")
	bad := volumeBody("v2", "vol-bad")

	resp, err := h.Handle(context.Background(), sqsEvent(good, bad))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("expected 1 partial failure, got %+v", resp.BatchItemFailures)
	}
	// MessageId for the second record is 'b'.
	if resp.BatchItemFailures[0].ItemIdentifier != "b" {
		t.Fatalf("failure identifier = %q", resp.BatchItemFailures[0].ItemIdentifier)
	}
}

func TestHandleAllSuccessEmptyFailures(t *testing.T) {
	h := testHandler(t)
	resp, err := h.Handle(context.Background(), sqsEvent(volumeBody("v1", "vol-ok1"), volumeBody("v2", "vol-ok2")))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("expected no failures, got %+v", resp.BatchItemFailures)
	}
}

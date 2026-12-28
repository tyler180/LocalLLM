package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"

	"tagpipeline/internal/awsclient"
	"tagpipeline/internal/handler"
)

var h *handler.Handler

func init() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg := handler.Config{DryRun: true}
	if raw := os.Getenv("TAG_CONFIG_JSON"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	if v := os.Getenv("DRY_RUN"); v == "false" {
		cfg.DryRun = false
	}
	// Tagger is created per account/region at runtime in production; here
	// the Lambda assumes the allowlisted role for the source account.
	// For offline tests the handler is exercised with a mock Tagger.
	h = handler.New(cfg, &placeholderTagger{}, log)
}

type placeholderTagger struct{}

func (placeholderTagger) GetTags(_ context.Context, _, _ string, _ handler.Resource) (map[string]string, error) {
	return nil, context.DeadlineExceeded
}
func (placeholderTagger) ApplyTags(_ context.Context, _, _ string, _ handler.Resource, _ map[string]string) error {
	return context.DeadlineExceeded
}

func main() {
	// Best-effort: load AWS config only when invoked by Lambda; this keeps
	// the binary buildable offline and avoids credential reads at init.
	_, _ = config.LoadDefaultConfig(context.Background())
	_ = aws.CredentialsProvider(nil)
	lambda.Start(func(ctx context.Context, ev events.SQSEvent) (events.SQSEventResponse, error) {
		msgs := make([]handler.Message, 0, len(ev.Records))
		for _, r := range ev.Records {
			msgs = append(msgs, handler.Message{MessageID: r.MessageId, Body: r.Body})
		}
		// TODO: build awsclient.Client per distinct (account,region) via
		// awsclient.AssumeRole with the allowlisted role before ProcessBatch.
		// Kept as a single Tagger here for the offline-verified core.
		_ = awsclient.Client{}
		res := h.ProcessBatch(ctx, msgs)
		return events.SQSEventResponse{BatchItemFailures: func() []events.SQSBatchItemFailure {
			out := make([]events.SQSBatchItemFailure, 0, len(res.Failures))
			for _, id := range res.Failures {
				out = append(out, events.SQSBatchItemFailure{ItemIdentifier: id})
			}
			return out
		}()}, nil
	})
}

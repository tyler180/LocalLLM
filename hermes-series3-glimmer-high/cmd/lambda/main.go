// Command lambda is the SQS -> Lambda entrypoint for tag compliance.
// It loads configuration from the environment (dry-run by default),
// builds an AWS SDK v2 factory that assumes allowlisted cross-account
// roles, and returns BatchItemFailures so the event source mapping
// redelivers only failed messages.
package main

import (
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"github.com/example/tag-compliance/internal/awsclients"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/processor"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}
	factory, err := awsclients.New(context.Background(), cfg)
	if err != nil {
		log.Fatalf("build AWS clients: %v", err)
	}
	proc := processor.New(cfg, factory, processor.WithLogger(logger))

	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		records := make([]processor.Record, 0, len(sqsEvent.Records))
		for _, r := range sqsEvent.Records {
			records = append(records, processor.Record{MessageID: r.MessageId, Body: r.Body})
		}
		failures, err := proc.ProcessBatch(ctx, records)
		if err != nil {
			// Batch-level failure (e.g. cancelled before any record ran):
			// return an error so the event source mapping retries the
			// whole batch rather than deleting it.
			return events.SQSEventResponse{}, err
		}
		resp := events.SQSEventResponse{BatchItemFailures: make([]events.SQSBatchItemFailure, 0, len(failures))}
		for _, f := range failures {
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: f.ItemIdentifier})
		}
		// Structured, machine-readable summary for CloudWatch Logs Insights.
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"level": "INFO", "msg": "batch processed",
			"records": len(records), "failures": len(resp.BatchItemFailures),
			"dry_run": cfg.DryRun,
		})
		return resp, nil
	})
}

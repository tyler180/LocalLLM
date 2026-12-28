package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	awscfg "github.com/aws/aws-sdk-go-v2/config"

	"github.com/example/tag-compliance/internal/awsclient"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/handler"
)

// Lambda entrypoint. The SQS event source mapping is configured with
// function_response_types = ["ReportBatchItemFailures"], so the
// SQSEventResponse returned here deletes only the messages that
// succeeded; failed messages return to the queue (and eventually the
// DLQ) instead of being retried as a whole batch.
func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	cfg, err := config.LoadFromEnv()
	if err != nil {
		logger.Error("invalid_configuration", "error", err.Error())
		os.Exit(1)
	}
	// The base AWS config uses the Lambda execution role credentials.
	// No credentials are read from disk or the environment by this code;
	// the SDK default chain resolves the execution role.
	base, err := awscfg.LoadDefaultConfig(context.Background())
	if err != nil {
		logger.Error("load_aws_config_failed", "error", err.Error())
		os.Exit(1)
	}
	h := handler.New(cfg, awsclient.Factory(cfg, base), logger)
	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		records := make([]handler.SQSRecord, 0, len(sqsEvent.Records))
		for _, r := range sqsEvent.Records {
			records = append(records, handler.SQSRecord{
				MessageID: r.MessageId,
				Body:      r.Body,
			})
		}
		failures, err := h.Handle(ctx, handler.SQSEvent{Records: records})
		if err != nil {
			return events.SQSEventResponse{}, err
		}
		resp := events.SQSEventResponse{
			BatchItemFailures: make([]events.SQSBatchItemFailure, 0, len(failures)),
		}
		for _, f := range failures {
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{
				ItemIdentifier: f.ItemIdentifier,
			})
		}
		// Keep the log JSON-decodable for metric filters: one summary line.
		if len(failures) > 0 {
			logger.Warn("batch_item_failures", "count", len(failures), "failures", resp.BatchItemFailures)
		}
		return resp, nil
	})
}

package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"tagcompliance/internal/tagcompliance"
)

// Handler processes SQS batches and returns batchItemFailures so only
// failed messages are retried/redriven. The event source mapping must
// set FunctionResponseTypes = ["ReportBatchItemFailures"].
type Handler struct {
	proc *tagcompliance.Processor
}

func (h Handler) Handle(ctx context.Context, batch events.SQSEvent) (events.SQSEventResponse, error) {
	failed := h.proc.ProcessBatch(ctx, batch.Records)
	out := make([]events.SQSBatchItemFailure, 0, len(failed))
	for _, id := range failed {
		out = append(out, events.SQSBatchItemFailure{ItemIdentifier: id})
	}
	return events.SQSEventResponse{BatchItemFailures: out}, nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := tagcompliance.LoadConfig(nil)
	if err != nil {
		logger.Error("bad config", "error", err.Error())
		os.Exit(1)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		logger.Error("load aws config", "error", err.Error())
		os.Exit(1)
	}
	client := tagcompliance.NewSDKClient(awsCfg, cfg)
	lambda.Start(Handler{proc: tagcompliance.NewProcessor(cfg, client, logger)})
}

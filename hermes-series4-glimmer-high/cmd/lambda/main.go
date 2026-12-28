// Command lambda is the SQS-triggered tag-compliance Lambda.
//
// It processes one SQS batch per invocation, using partial batch
// responses (ReportBatchItemFailures) so only the records that failed are
// retried; the rest are deleted from the queue. Configuration comes from
// environment variables (see internal/config). Dry-run defaults to on.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagcompliance/internal/awsclients"
	"tagcompliance/internal/config"
	"tagcompliance/internal/processor"
)

// handler adapts the aws-lambda-go SQS event type to the processor's
// internal event type, then converts results to a partial batch response.
func handler(ctx context.Context, sqsEvent events.SQSEvent) (processor.PartialBatchResponse, error) {
	cfg, err := config.FromEnv()
	if err != nil {
		// A configuration error is not a per-record failure; returning it
		// fails the whole invocation and the event source mapping retries
		// the batch, surfacing the misconfiguration in alarms/logs.
		return processor.PartialBatchResponse{}, err
	}
	factory, err := awsclients.NewFactory(ctx, cfg)
	if err != nil {
		return processor.PartialBatchResponse{}, err
	}
	p := processor.New(cfg, factory, slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	in := processor.SQSEvent{Records: make([]processor.SQSRecord, 0, len(sqsEvent.Records))}
	for _, r := range sqsEvent.Records {
		in.Records = append(in.Records, processor.SQSRecord{
			MessageID:     r.MessageId,
			ReceiptHandle: r.ReceiptHandle,
			Body:          r.Body,
		})
	}
	results, err := p.ProcessBatch(ctx, in)
	if err != nil {
		// ProcessBatch only returns an error on context cancellation.
		// Report every record as failed so none are lost.
		resp := processor.PartialBatchResponse{BatchItemFailures: make([]processor.BatchItemFailure, 0, len(in.Records))}
		for _, r := range in.Records {
			resp.BatchItemFailures = append(resp.BatchItemFailures, processor.BatchItemFailure{ItemIdentifier: r.MessageID})
		}
		return resp, nil
	}
	return processor.Failures(results, in.Records), nil
}

func main() {
	// ReportBatchItemFailures is configured on the event source mapping in
	// Terraform; the handler returns the partial response shape.
	lambda.Start(handler)
}

// Keep encoding/json referenced for the partial response JSON contract in
// tests that marshal processor.PartialBatchResponse.
var _ = json.Marshal

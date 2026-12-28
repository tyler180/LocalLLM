// Package handler adapts the AWS Lambda SQS event shape to the pipeline and
// translates results into Lambda's partial batch item failures response.
package handler

import (
	"context"
	"log/slog"

	"github.com/aws/aws-lambda-go/events"

	"tagenforcer/internal/config"
	"tagenforcer/internal/pipeline"
)

// Handler converts SQS events into pipeline batches.
type Handler struct {
	cfg    *config.Config
	proc   *pipeline.Processor
	logger *slog.Logger
}

// New builds the Lambda handler.
func New(cfg *config.Config, proc *pipeline.Processor, logger *slog.Logger) *Handler {
	return &Handler{cfg: cfg, proc: proc, logger: logger}
}

// Handle processes one SQS event. Messages whose pipeline outcome is
// OutcomeFailed are omitted from the success set by returning them in
// BatchItemFailures, so SQS redelivers them; everything else (processed,
// skipped, dropped-permanent) is acknowledged. This requires the event
// source mapping to use FunctionResponseType=PartialBatchItemFailures.
func (h *Handler) Handle(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	msgs := make([]pipeline.Message, 0, len(sqsEvent.Records))
	for _, rec := range sqsEvent.Records {
		msgs = append(msgs, pipeline.Message{
			MessageID:     rec.MessageId,
			ReceiptHandle: rec.ReceiptHandle,
			Body:          rec.Body,
		})
	}

	results := h.proc.ProcessBatch(ctx, msgs)

	var failures []events.SQSBatchItemFailure
	counts := map[pipeline.Outcome]int{}
	for _, res := range results {
		counts[res.Outcome]++
		if res.Outcome == pipeline.OutcomeFailed {
			failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: res.MessageID})
		}
	}

	h.logger.Info("batch_complete",
		"received", len(msgs),
		"processed", counts[pipeline.OutcomeProcessed],
		"skipped", counts[pipeline.OutcomeSkipped],
		"dropped", counts[pipeline.OutcomeDropped],
		"failed", counts[pipeline.OutcomeFailed],
		"dry_run", h.cfg.DryRun,
	)

	return events.SQSEventResponse{BatchItemFailures: failures}, nil
}

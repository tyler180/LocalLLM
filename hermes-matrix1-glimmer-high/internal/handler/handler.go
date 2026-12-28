// Package handler adapts SQS Lambda events to the processor and shapes
// the response for ReportBatchItemFailures. It is independent of
// aws-lambda-go types so it can be tested without a Lambda runtime.
package handler

import (
	"context"
	"log/slog"

	"example.com/tagcompliance/internal/processor"
)

// SQSRecord is the subset of an SQS record the handler needs.
type SQSRecord struct {
	MessageID string `json:"messageId"`
	Body      string `json:"body"`
}

// SQSEvent is the Lambda SQS event payload.
type SQSEvent struct {
	Records []SQSRecord `json:"Records"`
}

// BatchItemFailure is one entry of the partial-failure response.
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

// Response is what the Lambda returns when the event source mapping has
// function_response_types = ["ReportBatchItemFailures"]. Only failed
// message IDs are listed; all other records are deleted by SQS.
type Response struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}

// Handler runs the processor over an SQSEvent and converts its failures
// into a partial-failure response. A context cancellation is reported as
// failures for every record that did not complete, so SQS redelivers
// instead of deleting work that was never done.
type Handler struct {
	proc   *processor.Processor
	logger *slog.Logger
}

func New(proc *processor.Processor, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{proc: proc, logger: logger}
}

func (h *Handler) Handle(ctx context.Context, ev SQSEvent) (Response, error) {
	if len(ev.Records) == 0 {
		return Response{BatchItemFailures: []BatchItemFailure{}}, nil
	}
	recs := make([]processor.Record, 0, len(ev.Records))
	for _, r := range ev.Records {
		recs = append(recs, processor.Record{MessageID: r.MessageID, Body: r.Body})
	}
	res := h.proc.ProcessBatch(ctx, recs)
	failures := make([]BatchItemFailure, 0, len(res.Failures))
	for _, id := range res.Failures {
		failures = append(failures, BatchItemFailure{ItemIdentifier: id})
	}
	h.logger.Info("batch processed",
		"records", len(ev.Records), "succeeded", res.Succeeded,
		"failures", len(failures))
	if ctx.Err() != nil {
		// ProcessBatch already returns unprocessed records as failures;
		// surface the cancellation as a batch-level error is wrong for
		// partial-failure reporting (it would fail ALL records). Return
		// the computed failures and log the cancellation instead.
		h.logger.Warn("batch context cancelled, unprocessed records reported as failures", "error", ctx.Err().Error())
	}
	return Response{BatchItemFailures: failures}, nil
}

// Package handler adapts the AWS Lambda SQS event source to the pipeline,
// using partial batch item failures (ReportBatchItemFailures) so only
// retryable messages are redelivered.
package handler

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"github.com/example/tag-compliance/internal/pipeline"
)

// SQSHandler processes SQS events with partial batch failure reporting.
type SQSHandler struct {
	proc *pipeline.Processor
}

// NewSQSHandler builds the handler.
func NewSQSHandler(proc *pipeline.Processor) *SQSHandler {
	return &SQSHandler{proc: proc}
}

// Handle converts an SQS event into pipeline messages, processes them, and
// returns BatchItemFailures for every retryable outcome. Non-retryable
// outcomes (malformed, missing resource, unsupported, ASG-skipped,
// duplicates) are acknowledged so they are not redelivered.
func (h *SQSHandler) Handle(ctx context.Context, event events.SQSEvent) (events.SQSEventResponse, error) {
	msgs := make([]pipeline.SQSMessage, 0, len(event.Records))
	for _, rec := range event.Records {
		msgs = append(msgs, pipeline.SQSMessage{
			MessageID: rec.MessageId,
			Body:      rec.Body,
		})
	}

	results := h.proc.ProcessBatch(ctx, msgs)

	var failures []events.SQSBatchItemFailure
	for _, res := range results {
		if res.Retryable {
			failures = append(failures, events.SQSBatchItemFailure{
				ItemIdentifier: res.MessageID,
			})
		}
	}

	slog.Info("batch processed",
		"total", len(msgs),
		"failed", len(failures),
		"outcomes", outcomeSummary(results))

	return events.SQSEventResponse{BatchItemFailures: failures}, nil
}

func outcomeSummary(results []pipeline.MessageResult) string {
	counts := map[pipeline.Outcome]int{}
	for _, r := range results {
		counts[r.Outcome]++
	}
	out := ""
	for o, n := range counts {
		if out != "" {
			out += " "
		}
		out += fmt.Sprintf("%s=%d", o, n)
	}
	return out
}

// Start wires the processor into the Lambda loop. main calls this; tests
// call Handle directly.
func Start(proc *pipeline.Processor) {
	lambda.Start(NewSQSHandler(proc).Handle)
}

// Logger builds the structured JSON logger from configuration.
func Logger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

package handler

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	lambdaevents "github.com/aws/aws-lambda-go/events"

	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/tagging"
)

// Handler consumes SQS records (EventBridge -> CloudTrail events) and
// reports partial batch failures via lambdaevents.SQSEventResponse, so the
// Lambda event source mapping only redrives the records that failed.
//
// Semantics:
//   - Malformed messages, unmapped / non-allowlisted accounts, Auto Scaling
//     instances, conflicts and not-found resources are consumed (success).
//     Retrying them cannot change the outcome.
//   - Throttling / transient API errors and context cancellation return a
//     batch-item failure for that record only; SQS redrives it and the DLQ
//     (maxReceiveCount) bounds the retries.
//   - Duplicate delivery of the same CloudTrail eventID within one batch is
//     processed once; the duplicate is consumed. Across batches the tagging
//     itself is idempotent: existing tags are preserved and only missing
//     required tags are added.
//   - At most cfg.MaxConcurrency records are processed at once (default 5).
type Handler struct {
	cfg       config.Config
	processor *tagging.Processor
	log       *slog.Logger
}

func New(cfg config.Config, p *tagging.Processor, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	return &Handler{cfg: cfg, processor: p, log: log}
}

// Handle implements the Lambda handler signature.
func (h *Handler) Handle(ctx context.Context, sqsEvent lambdaevents.SQSEvent) (lambdaevents.SQSEventResponse, error) {
	type result struct {
		messageID string
		fail      bool
	}
	sem := make(chan struct{}, h.cfg.MaxConcurrency)
	seen := map[string]bool{} // eventID -> already processed in this batch
	var seenMu sync.Mutex
	var mu sync.Mutex
	var failures []string

	var wg sync.WaitGroup
	for _, record := range sqsEvent.Records {
		wg.Add(1)
		go func(record lambdaevents.SQSMessage) {
			defer wg.Done()
			// Bound concurrency; respect cancellation while waiting.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failures = append(failures, record.MessageId)
				mu.Unlock()
				h.log.Warn("batch item failed: context cancelled before processing",
					"message_id", record.MessageId, "error", ctx.Err().Error())
				return
			}
			ev, err := events.Parse(record.Body)
			if err != nil {
				// Malformed: consume it. Logging, never a batch failure.
				h.log.Warn("malformed message consumed",
					"message_id", record.MessageId, "error", err.Error())
				return
			}
			if ev.EventID != "" {
				seenMu.Lock()
				if seen[ev.EventID] {
					seenMu.Unlock()
					h.log.Info("duplicate event consumed",
						"message_id", record.MessageId, "event_id", ev.EventID)
					return
				}
				seen[ev.EventID] = true
				seenMu.Unlock()
			}
			if _, err := h.processor.Process(ctx, ev); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					h.log.Warn("batch item failed: context error",
						"message_id", record.MessageId, "event_id", ev.EventID, "error", err.Error())
				} else {
					h.log.Warn("batch item failed: retryable error",
						"message_id", record.MessageId, "event_id", ev.EventID, "error", err.Error())
				}
				mu.Lock()
				failures = append(failures, record.MessageId)
				mu.Unlock()
			}
		}(record)
	}
	wg.Wait()

	resp := lambdaevents.SQSEventResponse{}
	for _, id := range failures {
		resp.BatchItemFailures = append(resp.BatchItemFailures, lambdaevents.SQSBatchItemFailure{ItemIdentifier: id})
	}
	return resp, nil
}

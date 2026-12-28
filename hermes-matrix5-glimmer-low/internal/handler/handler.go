package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"tagpipeline/internal/config"
	"tagpipeline/internal/event"
	"tagpipeline/internal/tagging"

	"github.com/aws/aws-lambda-go/events"
)

// Handler processes an SQS batch and reports per-message failures using
// the Lambda partial-batch-response contract (ReportBatchItemFailures).
type Handler struct {
	cfg  config.Config
	proc *tagging.Processor
	log  *slog.Logger
	mu   sync.Mutex
	seen map[string]struct{} // eventID+resource dedup within process lifetime
}

// New builds a Handler. proc must be non-nil.
func New(cfg config.Config, proc *tagging.Processor, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	return &Handler{cfg: cfg, proc: proc, log: log, seen: map[string]struct{}{}}
}

// Response mirrors events.SQSEventResponse.
type Response struct {
	BatchItemFailures []events.SQSBatchItemFailure `json:"batchItemFailures"`
}

// Handle processes records concurrently (bounded by cfg.Concurrency),
// respecting context cancellation. Records that fail with retryable
// errors are reported for redrive; permanently bad messages are also
// reported so SQS eventually moves them to the DLQ after maxReceiveCount.
func (h *Handler) Handle(ctx context.Context, sqsEvent events.SQSEvent) (Response, error) {
	if h.cfg.Concurrency <= 0 {
		h.cfg.Concurrency = config.DefaultConcurrency
	}
	sem := make(chan struct{}, h.cfg.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []events.SQSBatchItemFailure

	for _, rec := range sqsEvent.Records {
		wg.Add(1)
		go func(rec events.SQSMessage) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
				return
			}
			if err := h.processOne(ctx, rec); err != nil {
				h.log.Error("message failed", "message_id", rec.MessageId, "error", err.Error())
				mu.Lock()
				failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
			}
		}(rec)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return Response{BatchItemFailures: failures}, fmt.Errorf("batch cancelled: %w", err)
	}
	return Response{BatchItemFailures: failures}, nil
}

func (h *Handler) processOne(ctx context.Context, rec events.SQSMessage) error {
	parsed, err := event.Parse(rec.Body)
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	h.mu.Lock()
	key := parsed.EventID + "|" + parsed.AccountID + "|" + parsed.Region
	if _, dup := h.seen[key]; dup {
		h.mu.Unlock()
		h.log.Info("duplicate delivery ignored", "event_id", parsed.EventID, "message_id", rec.MessageId)
		return nil
	}
	h.mu.Unlock()
	// Process first, then mark seen only on success, so a failed first
	// attempt can be retried by redelivery.
	results, err := h.proc.Process(ctx, parsed)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.seen[key] = struct{}{}
	h.mu.Unlock()
	for _, r := range results {
		attrs := []any{
			"event_id", parsed.EventID, "message_id", rec.MessageId,
			"resource_type", string(r.Target.Type), "resource_id", r.Target.ID,
			"account_id", r.Target.AccountID, "region", r.Target.Region,
			"dry_run", r.DryRun,
		}
		if r.Skipped != "" {
			h.log.Info("resource skipped", append(attrs, "reason", r.Skipped)...)
			continue
		}
		if len(r.Conflicts) > 0 {
			h.log.Warn("tag conflict preserved existing value", append(attrs, "conflicts", r.Conflicts)...)
		}
		if r.DryRun {
			h.log.Info("dry-run: would write tags", append(attrs, "would_write", r.WouldWrite)...)
		} else {
			h.log.Info("tags applied", append(attrs, "written", r.Written)...)
		}
	}
	return nil
}

// MarshalResponse is a helper for tests / debugging.
func MarshalResponse(r Response) ([]byte, error) {
	return json.Marshal(r)
}

// Package pipeline orchestrates SQS batch processing: parse events, plan
// tags, apply them with bounded concurrency, and report partial batch
// failures with retry semantics.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aws/smithy-go"

	"tagpipeline/internal/events"
	"tagpipeline/internal/tagger"
)

// Message is one SQS record as far as the pipeline is concerned.
type Message struct {
	MessageID     string
	ReceiptHandle string
	Body          string
}

// ItemFailure is one entry of an SQS partial batch response.
type ItemFailure struct {
	MessageID string
}

// BatchResult is the pipeline outcome for one SQS batch.
type BatchResult struct {
	Failures []ItemFailure
	// Processed counts messages that completed without error.
	Processed int
	// Skipped counts messages intentionally not actioned (ASG-managed,
	// duplicate, unsupported, missing resource).
	Skipped int
}

// Processor turns parsed events into tag plans and applies them.
type Processor struct {
	cfg      ProcessorConfig
	ec2      tagger.Applier
	rds      tagger.Applier
	describe DescribeFunc
	log      *slog.Logger
}

// DescribeFunc fetches existing tags for a resource. The bool reports
// whether existing tags are known; the error is returned when the read
// failed. Missing resources yield *tagger.ErrResourceNotFound.
type DescribeFunc func(ctx context.Context, service events.Service, region, account, resourceID string) ([]tagger.Tag, bool, error)

// ProcessorConfig tunes the processor.
type ProcessorConfig struct {
	// Environments maps source account -> enforced environment value.
	Environments map[string]string
	// DefaultEnvironment applied when the account is unmapped. Empty means
	// do not guess.
	DefaultEnvironment string
	// RequiredTags enforced on every resource.
	RequiredTags []string
	// MaxConcurrency bounds in-flight resource tagging (hard-capped at 5).
	MaxConcurrency int
	// DryRun disables all AWS mutations.
	DryRun bool
	// RetryBackoff is the base delay for throttling retries.
	RetryBackoff time.Duration
	// MaxRetries per resource on retryable (throttling/transient) errors.
	MaxRetries int
}

const maxAllowedConcurrency = 5

// NewProcessor validates cfg and builds a Processor.
func NewProcessor(cfg ProcessorConfig, ec2, rds tagger.Applier, describe DescribeFunc, log *slog.Logger) (*Processor, error) {
	if log == nil {
		return nil, errors.New("pipeline: logger is required")
	}
	if ec2 == nil || rds == nil {
		return nil, errors.New("pipeline: ec2 and rds appliers are required")
	}
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = 1
	}
	if cfg.MaxConcurrency > maxAllowedConcurrency {
		cfg.MaxConcurrency = maxAllowedConcurrency
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 200 * time.Millisecond
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	return &Processor{cfg: cfg, ec2: ec2, rds: rds, describe: describe, log: log}, nil
}

// ProcessBatch handles one SQS batch. It never returns an error for
// per-message problems: those become ItemFailures so SQS can redeliver
// individually. A non-nil error means the batch itself could not be
// processed (e.g. context cancellation) and the whole batch should be
// retried by not acknowledging anything.
func (p *Processor) ProcessBatch(ctx context.Context, msgs []Message) (BatchResult, error) {
	var result BatchResult

	type parsedMsg struct {
		msg   Message
		event events.Event
	}

	// Phase 1: parse. Parse failures are terminal for the message (malformed
	// input will never become valid): report as failure so it lands on the
	// DLQ via redrive, but do not retry the whole batch.
	var parsed []parsedMsg
	for _, m := range msgs {
		evs, err := events.Parse(m.Body)
		if err != nil {
			p.log.Error("malformed message", "messageId", m.MessageID, "err", err)
			result.Failures = append(result.Failures, ItemFailure{MessageID: m.MessageID})
			continue
		}
		// A body may carry several records; process each. Any single event
		// failing fails the message.
		for _, ev := range evs {
			parsed = append(parsed, parsedMsg{msg: m, event: ev})
		}
		result.Processed++
	}

	// Phase 2: apply with bounded concurrency and in-batch dedup.
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var mu sync.Mutex
	seen := map[string]bool{} // resourceKey -> already handled in this batch
	var wg sync.WaitGroup
	var applyFailMu sync.Mutex
	failedMsgs := map[string]bool{}

	for _, pm := range parsed {
		if err := ctx.Err(); err != nil {
			// Cancellation: stop dispatching; caller gets an error and the
			// whole batch is retried by SQS.
			return BatchResult{}, fmt.Errorf("pipeline: batch cancelled: %w", err)
		}
		if pm.event.AutoScaling {
			p.log.Info("skipping Auto Scaling managed event",
				"messageId", pm.msg.MessageID,
				"eventName", pm.event.EventName,
				"eventID", pm.event.EventID)
			result.Skipped++
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(pm parsedMsg) {
			defer wg.Done()
			defer func() { <-sem }()

			msgFailed := false
			for _, res := range pm.event.Resources {
				key := resourceKey(pm.event, res.ID)

				mu.Lock()
				dup := seen[key]
				seen[key] = true
				mu.Unlock()
				if dup {
					p.log.Info("duplicate resource within batch, skipping",
						"messageId", pm.msg.MessageID, "resourceId", res.ID)
					continue
				}

				if err := p.processResource(ctx, pm.msg, pm.event, res); err != nil {
					var nf *tagger.ErrResourceNotFound
					if errors.As(err, &nf) {
						// Terminal: resource is gone. Drop the message
						// (do not add to failures) so we do not poison the
						// queue; log loudly for operators.
						p.log.Warn("resource not found, dropping message",
							"messageId", pm.msg.MessageID,
							"resourceId", res.ID,
							"err", err)
						continue
					}
					if errors.Is(err, context.Canceled) {
						// Propagate cancellation upward.
						p.log.Warn("cancelled while processing resource",
							"messageId", pm.msg.MessageID, "resourceId", res.ID)
						continue
					}
					p.log.Error("resource processing failed",
						"messageId", pm.msg.MessageID,
						"resourceId", res.ID,
						"err", err)
					msgFailed = true
				}
			}
			if msgFailed {
				applyFailMu.Lock()
				failedMsgs[pm.msg.MessageID] = true
				applyFailMu.Unlock()
			}
		}(pm)
	}
	wg.Wait()

	// Any in-flight goroutine may still observe cancellation; surface it.
	if err := ctx.Err(); err != nil {
		return BatchResult{}, fmt.Errorf("pipeline: batch cancelled: %w", err)
	}

	for _, m := range msgs {
		if failedMsgs[m.MessageID] {
			result.Failures = append(result.Failures, ItemFailure{MessageID: m.MessageID})
		}
	}
	return result, nil
}

// resourceKey dedups (account, region, service, id) within a batch.
func resourceKey(ev events.Event, id string) string {
	return fmt.Sprintf("%s|%s|%s|%s", ev.SourceAccount, ev.AWSRegion, ev.EventName, id)
}

// processResource plans and applies tags for one resource, retrying
// transient/throttling errors up to MaxRetries with exponential backoff.
func (p *Processor) processResource(ctx context.Context, msg Message, ev events.Event, res events.Resource) error {
	service := events.ServiceEC2
	if ev.EventName == "CreateDBInstance" {
		service = events.ServiceRDS
	}

	// Read existing tags to preserve them and detect conflicts. A missing
	// resource is terminal, not retryable.
	var existing []tagger.Tag
	var known bool
	if p.describe != nil && !p.cfg.DryRun {
		var err error
		existing, known, err = p.describe(ctx, service, res.Region, ev.SourceAccount, res.ID)
		if err != nil {
			return err
		}
	}

	plan := tagger.Build(tagger.PlanInput{
		ResourceID:          res.ID,
		AccountEnvironments: p.cfg.Environments,
		SourceAccount:       ev.SourceAccount,
		Region:              res.Region,
		CallerCreatedBy:     ev.Caller.CreatedBy,
		CreationTags:        ev.CreationTags,
		ExistingTags:        existing,
		ExistingTagsKnown:   known,
		DefaultEnvironment:  p.cfg.DefaultEnvironment,
		RequiredTags:        p.cfg.RequiredTags,
	})

	if len(plan.Conflicts) > 0 {
		conflictJSON, _ := json.Marshal(plan.Conflicts)
		p.log.Warn("tag conflict: preserving existing value",
			"messageId", msg.MessageID,
			"resourceId", res.ID,
			"conflicts", string(conflictJSON))
	}
	if len(plan.MissingRequired) > 0 {
		p.log.Error("resource missing required tags after plan",
			"messageId", msg.MessageID,
			"resourceId", res.ID,
			"missing", plan.MissingRequired)
		return fmt.Errorf("resource %s missing required tags %v", res.ID, plan.MissingRequired)
	}

	if len(plan.Desired) == 0 {
		p.log.Info("resource already compliant",
			"messageId", msg.MessageID,
			"resourceId", res.ID,
			"dryRun", p.cfg.DryRun)
		return nil
	}

	applier := p.ec2
	if service == events.ServiceRDS {
		applier = p.rds
	}

	var lastErr error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			backoff := p.cfg.RetryBackoff * (1 << (attempt - 1))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		applyRes, err := applier.Apply(ctx, plan, res.Region, ev.SourceAccount)
		if err == nil {
			p.log.Info("tags applied",
				"messageId", msg.MessageID,
				"resourceId", res.ID,
				"service", string(service),
				"region", res.Region,
				"account", ev.SourceAccount,
				"dryRun", applyRes.DryRun,
				"tagsAdded", len(applyRes.TagsAdded))
			return nil
		}
		var nf *tagger.ErrResourceNotFound
		if errors.As(err, &nf) {
			return err // terminal
		}
		if !isRetryable(err) {
			return err // permanent: e.g. access denied, invalid parameter
		}
		lastErr = err
		p.log.Warn("retryable error applying tags",
			"messageId", msg.MessageID,
			"resourceId", res.ID,
			"attempt", attempt+1,
			"err", err)
	}
	return fmt.Errorf("exhausted %d retries: %w", p.cfg.MaxRetries, lastErr)
}

// isRetryable classifies transient/throttling errors as retryable.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	retryableCodes := map[string]bool{
		"ThrottlingException":      true,
		"Throttling":               true,
		"RequestLimitExceeded":     true,
		"SlowDown":                 true,
		"TooManyRequestsException": true,
		"RequestThrottled":         true,
		"InternalError":            true,
		"ServiceUnavailable":       true,
		"RequestTimeout":           true,
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && retryableCodes[apiErr.ErrorCode()] {
		return true
	}
	msg := err.Error()
	for code := range retryableCodes {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

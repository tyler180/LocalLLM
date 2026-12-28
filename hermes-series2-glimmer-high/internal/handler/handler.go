// Package handler implements the SQS batch processor: parse each
// EventBridge/CloudTrail message, resolve source account and region,
// enforce the configured environment, and apply the required tags.
//
// Retry semantics (also documented in README.md):
//   - Retryable (throttling, 5xx, transient): the batch item is reported
//     as a failure (BatchItemFailures) so SQS redelivers it, subject to
//     the queue's redrive policy. In-handler retries with exponential
//     backoff happen first.
//   - Terminal (malformed message, unknown account, role not allowlisted,
//     missing resource, missing caller identity): the message is logged
//     and considered handled, so it is deleted instead of looping in SQS.
//     Retrying would not change the outcome without a config change.
//   - Tag conflicts (existing tag present but different from desired):
//     existing valid tags are preserved, the conflict is logged, and the
//     message is handled successfully.
package handler

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"tagcompliance/internal/config"
	"tagcompliance/internal/eventparse"
	"tagcompliance/internal/tagging"
)

// Message is one SQS record, reduced to what the handler needs.
type Message struct {
	MessageID string
	Body      string
}

// BatchItemFailure mirrors the Lambda partial-batch-response shape.
type BatchItemFailure struct {
	ItemIdentifier string `json:"ItemIdentifier"`
}

// Processor processes SQS batches. It is safe for concurrent use; the
// in-process duplicate guard is best-effort (see README limitations) and
// tagging itself is idempotent, so duplicates are safe even across
// invocations.
type Processor struct {
	cfg    config.Config
	tagger tagging.Tagger
	log    *slog.Logger

	sem chan struct{} // bounds in-flight messages to cfg.MaxConcurrency

	seenMu sync.Mutex
	seen   map[string]bool // dedup keys processed by this Processor
}

// NewProcessor builds a Processor. A nil logger uses slog.Default().
func NewProcessor(cfg config.Config, tagger tagging.Tagger, log *slog.Logger) *Processor {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = 5
	}
	return &Processor{
		cfg:    cfg,
		tagger: tagger,
		log:    log,
		sem:    make(chan struct{}, cfg.MaxConcurrency),
		seen:   make(map[string]bool),
	}
}

// Process handles a batch concurrently (at most MaxConcurrency messages
// in flight) and returns the IDs that should be retried by SQS. A
// non-nil error is returned only when the invocation context ends early
// (cancellation / deadline) before all messages could be attempted.
func (p *Processor) Process(ctx context.Context, msgs []Message) ([]BatchItemFailure, error) {
	if err := ctx.Err(); err != nil {
		// Nothing was attempted; report every item so SQS keeps them.
		failures := make([]BatchItemFailure, 0, len(msgs))
		for _, m := range msgs {
			failures = append(failures, BatchItemFailure{ItemIdentifier: m.MessageID})
		}
		return failures, err
	}

	type result struct {
		failure *BatchItemFailure
	}
	results := make([]*BatchItemFailure, len(msgs))
	var wg sync.WaitGroup
	for i, m := range msgs {
		wg.Add(1)
		go func(i int, m Message) {
			defer wg.Done()
			select {
			case p.sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = &BatchItemFailure{ItemIdentifier: m.MessageID}
				return
			}
			defer func() { <-p.sem }()
			if err := ctx.Err(); err != nil {
				results[i] = &BatchItemFailure{ItemIdentifier: m.MessageID}
				return
			}
			if failure, retryable := p.processOne(ctx, m); retryable {
				results[i] = &BatchItemFailure{ItemIdentifier: m.MessageID}
				_ = failure
			}
		}(i, m)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil && len(results) > 0 {
		// Context ended mid-batch: unattempted items are already marked
		// as failures above; surface the context error for observability.
		// Items that succeeded stay succeeded — they were tagged or
		// determined terminal before cancellation.
		return collectFailures(results), err
	}
	return collectFailures(results), nil
}

func collectFailures(results []*BatchItemFailure) []BatchItemFailure {
	var out []BatchItemFailure
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

// processOne handles a single message. It returns (failure, retryable):
// retryable=true means the caller should report this message as a batch
// item failure for SQS redelivery.
func (p *Processor) processOne(ctx context.Context, m Message) (*BatchItemFailure, bool) {
	parsed, err := eventparse.Parse([]byte(m.Body))
	if err != nil {
		// Malformed / unsupported: retrying the same bytes never helps.
		p.log.Warn("dropping malformed event",
			"message_id", m.MessageID, "error", err.Error())
		return nil, false
	}
	if parsed.SkipAutoScaling {
		p.log.Info("skipping Auto Scaling managed instance",
			"message_id", m.MessageID, "event_id", parsed.EventID,
			"account", parsed.Account, "region", parsed.Region)
		return nil, false
	}
	if parsed.CreatedBy == "" {
		p.log.Warn("dropping event with no usable caller identity",
			"message_id", m.MessageID, "event_id", parsed.EventID)
		return nil, false
	}
	env, ok := p.cfg.EnvironmentFor(parsed.Account)
	if !ok {
		p.log.Warn("dropping event from unmapped account",
			"message_id", m.MessageID, "event_id", parsed.EventID,
			"account", parsed.Account, "region", parsed.Region)
		return nil, false
	}
	// Cross-account guard: a source account other than our own must have
	// an allowlisted role. The real tagger re-checks this at AssumeRole
	// time; the handler checks early so fake-backed tests see the policy.
	if parsed.Account != p.cfg.OwnAccountID && p.cfg.OwnAccountID != "" {
		if _, ok := p.cfg.RoleFor(parsed.Account); !ok {
			p.log.Warn("dropping event: no allowlisted role for source account",
				"message_id", m.MessageID, "event_id", parsed.EventID,
				"account", parsed.Account)
			return nil, false
		}
	}

	desired := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   parsed.CreatedBy,
	}

	for _, ref := range parsed.Resources {
		if err := p.processResource(ctx, parsed, ref, desired, m.MessageID); err != nil {
			if tagging.IsRetryable(err) {
				p.log.Warn("retryable failure; reporting batch item failure",
					"message_id", m.MessageID, "event_id", parsed.EventID,
					"kind", ref.Kind, "resource", ref.ID, "error", err.Error())
				return &BatchItemFailure{ItemIdentifier: m.MessageID}, true
			}
			if tagging.IsNotFound(err) {
				p.log.Warn("resource not found; dropping event",
					"message_id", m.MessageID, "event_id", parsed.EventID,
					"kind", ref.Kind, "resource", ref.ID, "error", err.Error())
				return nil, false
			}
			// Unknown error: fail the item so it can be redriven/DLQ'd
			// rather than silently dropped.
			p.log.Error("tagging failed",
				"message_id", m.MessageID, "event_id", parsed.EventID,
				"kind", ref.Kind, "resource", ref.ID, "error", err.Error())
			return &BatchItemFailure{ItemIdentifier: m.MessageID}, true
		}
	}
	return nil, false
}

// processResource applies the desired tags to one resource, preserving
// existing valid tags and reporting conflicts. Duplicate deliveries of
// the same event for the same resource are suppressed in-process.
func (p *Processor) processResource(ctx context.Context, parsed eventparse.ParsedEvent, ref eventparse.ResourceRef, desired map[string]string, messageID string) error {
	key := dedupKey(parsed, ref)
	p.seenMu.Lock()
	if p.seen[key] {
		p.seenMu.Unlock()
		p.log.Info("duplicate delivery suppressed", "key", key, "message_id", messageID)
		return nil
	}
	p.seen[key] = true
	p.seenMu.Unlock()

	var existing map[string]string
	getErr := p.withRetry(ctx, func() error {
		var err error
		existing, err = p.tagger.GetTags(ctx, ref)
		return err
	})
	if getErr != nil {
		return getErr
	}

	toApply := map[string]string{}
	var conflicts []string
	for k, want := range desired {
		if have, ok := existing[k]; ok && have != "" {
			if have != want {
				conflicts = append(conflicts, fmt.Sprintf("%s: existing=%q desired=%q", k, have, want))
			}
			continue // preserve existing valid tag
		}
		toApply[k] = want
	}
	if len(conflicts) > 0 {
		p.log.Warn("tag conflict; preserving existing tags",
			"event_id", parsed.EventID, "kind", ref.Kind, "resource", ref.ID,
			"account", ref.Account, "region", ref.Region, "conflicts", conflicts)
	}
	if len(toApply) == 0 {
		p.log.Info("resource already compliant",
			"event_id", parsed.EventID, "kind", ref.Kind, "resource", ref.ID,
			"account", ref.Account, "region", ref.Region)
		return nil
	}
	if p.cfg.DryRun {
		p.log.Info("dry-run: would apply tags",
			"event_id", parsed.EventID, "kind", ref.Kind, "resource", ref.ID,
			"account", ref.Account, "region", ref.Region, "tags", toApply)
		return nil
	}
	if err := p.withRetry(ctx, func() error {
		return p.tagger.ApplyTags(ctx, ref, toApply)
	}); err != nil {
		return err
	}
	p.log.Info("tags applied",
		"event_id", parsed.EventID, "kind", ref.Kind, "resource", ref.ID,
		"account", ref.Account, "region", ref.Region, "tags", toApply)
	return nil
}

func dedupKey(parsed eventparse.ParsedEvent, ref eventparse.ResourceRef) string {
	return parsed.EventID + "|" + string(ref.Kind) + "|" + ref.ID + "|" + ref.Account + "|" + ref.Region
}

// withRetry runs fn up to cfg.MaxRetries times, retrying only retryable
// errors with exponential backoff and jitter, honouring context
// cancellation. The returned error is the last one seen.
func (p *Processor) withRetry(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !tagging.IsRetryable(lastErr) || attempt == p.cfg.MaxRetries {
			return lastErr
		}
		delay := time.Duration(100*(1<<attempt)) * time.Millisecond
		delay += time.Duration(rand.Int63n(int64(delay/2) + 1))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

// Package processor turns a batch of SQS messages into per-message
// outcomes. Successful, skipped, duplicate, malformed and permanent
// failures are consumed; only retryable failures are reported back as
// BatchItemFailures so SQS redelivers just those messages.
package processor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	lambdaevents "github.com/aws/aws-lambda-go/events"

	"tagcompliance/internal/awsclients"
	"tagcompliance/internal/config"
	tagevents "tagcompliance/internal/events"
	"tagcompliance/internal/tags"
)

// Outcome values emitted in structured logs.
const (
	OutcomeTagged             = "tagged"
	OutcomeDryRun             = "dry_run"
	OutcomeAlreadyTagged      = "already_tagged"
	OutcomeConflict           = "conflict"
	OutcomeSkippedAutoScaling = "skipped_autoscaling"
	OutcomeSkippedAPIError    = "skipped_api_error"
	OutcomeSkippedUnmapped    = "skipped_unmapped_account"
	OutcomeSkippedNoRole      = "skipped_no_allowlisted_role"
	OutcomeDuplicate          = "duplicate"
	OutcomeMalformed          = "malformed"
	OutcomeMissingResource    = "missing_resource"
	OutcomePermanent          = "permanent_failure"
	OutcomeRetryable          = "retryable_failure"
)

// Processor processes SQSEvent batches with bounded concurrency.
type Processor struct {
	cfg    config.Config
	tagger awsclients.Tagger
	logger *slog.Logger
}

// New builds a Processor. A nil logger uses slog.Default.
func New(cfg config.Config, tagger awsclients.Tagger, logger *slog.Logger) *Processor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Processor{cfg: cfg, tagger: tagger, logger: logger}
}

// Process handles one SQS batch. It returns the messages that should be
// retried (BatchItemFailures). Other messages are considered consumed
// even when they produced a logged outcome such as a conflict, a
// missing resource or a malformed payload.
func (p *Processor) Process(ctx context.Context, batch lambdaevents.SQSEvent) lambdaevents.SQSEventResponse {
	var (
		mu       sync.Mutex
		failures []lambdaevents.SQSBatchItemFailure
		seen     = map[string]bool{}
	)
	sem := make(chan struct{}, p.cfg.MaxConcurrent)
	var wg sync.WaitGroup

	for _, rec := range batch.Records {
		rec := rec
		// Claim the event ID before launching work so concurrent
		// duplicate deliveries are processed exactly once.
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ctx.Err() != nil {
				mu.Lock()
				failures = append(failures, lambdaevents.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
				return
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failures = append(failures, lambdaevents.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
				return
			}
			if retryable := p.processOne(ctx, rec, seen, &mu); retryable {
				mu.Lock()
				failures = append(failures, lambdaevents.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Slice(failures, func(i, j int) bool { return failures[i].ItemIdentifier < failures[j].ItemIdentifier })
	return lambdaevents.SQSEventResponse{BatchItemFailures: failures}
}

// processOne returns true when the message must be retried.
func (p *Processor) processOne(ctx context.Context, rec lambdaevents.SQSMessage, seen map[string]bool, mu *sync.Mutex) bool {
	pe, err := tagevents.Parse(rec.Body)
	if err != nil {
		if errors.Is(err, tagevents.ErrMalformed) {
			p.logger.Warn("message consumed as malformed", "message_id", rec.MessageId, "error", err.Error())
			return false
		}
		p.logger.Error("message parse failed", "message_id", rec.MessageId, "error", err.Error())
		return false
	}
	if pe.ErrorCode != "" {
		p.logger.Info("skipping failed API call", "outcome", OutcomeSkippedAPIError,
			"event_id", pe.EventID, "event_name", pe.EventName, "error_code", pe.ErrorCode,
			"account", pe.AccountID, "region", pe.Region)
		return false
	}
	if pe.AutoScaling {
		p.logger.Info("skipping autoscaling-managed resource", "outcome", OutcomeSkippedAutoScaling,
			"event_id", pe.EventID, "event_name", pe.EventName, "account", pe.AccountID, "region", pe.Region)
		return false
	}

	// In-batch deduplication: first delivery wins, later deliveries of
	// the same event ID are duplicates, not work.
	mu.Lock()
	if seen[pe.EventID] {
		mu.Unlock()
		p.logger.Info("duplicate delivery", "outcome", OutcomeDuplicate, "event_id", pe.EventID, "message_id", rec.MessageId)
		return false
	}
	seen[pe.EventID] = true
	mu.Unlock()

	env := p.cfg.EnvironmentFor(pe.AccountID)
	if env == "" {
		p.logger.Warn("account not in environment mapping", "outcome", OutcomeSkippedUnmapped,
			"event_id", pe.EventID, "account", pe.AccountID)
		return false
	}
	if p.cfg.RoleARNFor(pe.AccountID) == "" {
		p.logger.Warn("account has no allowlisted role", "outcome", OutcomeSkippedNoRole,
			"event_id", pe.EventID, "account", pe.AccountID)
		return false
	}
	if pe.CallerIdentity == "" {
		p.logger.Warn("caller identity not derivable", "outcome", OutcomeMalformed,
			"event_id", pe.EventID, "account", pe.AccountID)
		return false
	}

	desired := tags.Desired{Environment: env, ManagedBy: p.cfg.ManagedBy, CreatedBy: pe.CallerIdentity}
	if err := tags.ValidateDesired(desired); err != nil {
		p.logger.Warn("desired tags invalid", "outcome", OutcomePermanent, "event_id", pe.EventID, "error", err.Error())
		return false
	}

	anyRetryable := false
	for _, target := range pe.Targets {
		outcome := p.processTarget(ctx, pe, target, desired)
		if outcome == OutcomeRetryable {
			anyRetryable = true
		}
	}
	return anyRetryable
}

func (p *Processor) processTarget(ctx context.Context, pe *tagevents.ParsedEvent, target tagevents.Target, desired tags.Desired) string {
	existing, err := p.tagger.GetTags(ctx, pe.AccountID, pe.Region, target)
	if err != nil {
		switch {
		case errors.Is(err, awsclients.ErrNotFound):
			p.logger.Info("resource missing", "outcome", OutcomeMissingResource,
				"event_id", pe.EventID, "account", pe.AccountID, "region", pe.Region,
				"resource_type", string(target.Type), "resource_id", target.ID, "error", err.Error())
			return OutcomeMissingResource
		case awsclients.IsRetryable(err):
			p.logger.Warn("retryable read failure", "outcome", OutcomeRetryable,
				"event_id", pe.EventID, "account", pe.AccountID, "region", pe.Region,
				"resource_type", string(target.Type), "resource_id", target.ID, "error", err.Error())
			return OutcomeRetryable
		default:
			p.logger.Warn("permanent read failure", "outcome", OutcomePermanent,
				"event_id", pe.EventID, "account", pe.AccountID, "region", pe.Region,
				"resource_type", string(target.Type), "resource_id", target.ID, "error", err.Error())
			return OutcomePermanent
		}
	}

	dec := tags.Decide(desired, existing)
	base := []any{
		"event_id", pe.EventID, "event_name", pe.EventName,
		"account", pe.AccountID, "region", pe.Region,
		"resource_type", string(target.Type), "resource_id", target.ID,
		"dry_run", p.cfg.DryRun,
	}
	if len(dec.Conflicts) > 0 {
		args := append(append([]any{}, base...), "outcome", OutcomeConflict, "conflicts", dec.Conflicts)
		p.logger.Warn("tag conflicts preserved existing values", args...)
		if len(dec.ToApply) == 0 {
			return OutcomeConflict
		}
		// Fall through: still apply the missing (non-conflicting) keys.
	}
	if len(dec.ToApply) == 0 {
		args := append(append([]any{}, base...), "outcome", OutcomeAlreadyTagged)
		p.logger.Info("resource already tagged", args...)
		return OutcomeAlreadyTagged
	}
	if p.cfg.DryRun {
		args := append(append([]any{}, base...), "outcome", OutcomeDryRun, "would_apply", sortedKeys(dec.ToApply))
		p.logger.Info("dry run: would apply tags", args...)
		return OutcomeDryRun
	}
	if err := p.tagger.ApplyTags(ctx, pe.AccountID, pe.Region, target, dec.ToApply); err != nil {
		if awsclients.IsRetryable(err) {
			args := append(append([]any{}, base...), "outcome", OutcomeRetryable, "error", err.Error())
			p.logger.Warn("retryable apply failure", args...)
			return OutcomeRetryable
		}
		args := append(append([]any{}, base...), "outcome", OutcomePermanent, "error", err.Error())
		p.logger.Warn("permanent apply failure", args...)
		return OutcomePermanent
	}
	args := append(append([]any{}, base...), "outcome", OutcomeTagged, "applied", sortedKeys(dec.ToApply))
	p.logger.Info("tags applied", args...)
	return OutcomeTagged
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var _ = fmt.Sprintf

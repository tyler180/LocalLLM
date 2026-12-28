// Package pipeline orchestrates end-to-end processing of SQS messages:
// parse the CloudTrail event, dedupe, resolve account/region, compute the
// tag plan, and apply it through the tagger. It is bounded by
// cfg.MaxConcurrency, respects context cancellation, and classifies every
// outcome as retryable (report as an SQS batch item failure) or permanent
// (acknowledge and log).
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/dedup"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/identity"
	"github.com/example/tag-compliance-pipeline/internal/model"
	"github.com/example/tag-compliance-pipeline/internal/policy"
	"github.com/example/tag-compliance-pipeline/internal/retry"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// Message is the minimal SQS message shape the pipeline needs, so the
// orchestrator stays testable without the Lambda/SQS SDK types.
type Message struct {
	ID   string
	Body string
}

// Result is the outcome for one message. Retryable results must be reported
// as SQS batch item failures (ReportBatchItemFailures) so the message is
// redelivered; permanent results are acknowledged.
type Result struct {
	MessageID  string
	Decision   model.Decision
	Retryable  bool
	Err        error
	Violations []model.Violation
	Conflicts  []model.Conflict
}

// Processor processes message batches. A single Processor is safe for
// concurrent use and owns the dedupe cache and policy engine.
type Processor struct {
	cfg     *config.Config
	log     *slog.Logger
	dedup   *dedup.Cache
	policy  *policy.Engine
	factory tagger.Factory
}

// New creates a Processor. The tagger factory performs all AWS I/O and is
// injected so tests can substitute an in-memory fake.
func New(cfg *config.Config, log *slog.Logger, factory tagger.Factory) *Processor {
	return &Processor{
		cfg:     cfg,
		log:     log,
		dedup:   dedup.New(cfg.DedupTTL, cfg.DedupMaxEntries),
		policy:  policy.New(cfg),
		factory: factory,
	}
}

// ProcessBatch processes every message with at most cfg.MaxConcurrency in
// flight. If the context is cancelled, messages that have not started are
// returned as retryable "aborted" results and processing stops early; the
// batch response should report them as batch item failures.
func (p *Processor) ProcessBatch(ctx context.Context, msgs []Message) []Result {
	results := make([]Result, len(msgs))
	workers := p.cfg.MaxConcurrency
	if workers > len(msgs) {
		workers = len(msgs)
	}
	if workers < 1 && len(msgs) > 0 {
		workers = 1
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					results[i] = Result{
						MessageID: msgs[i].ID,
						Decision:  model.DecisionAborted,
						Retryable: true,
						Err:       ctx.Err(),
					}
					continue
				}
				results[i] = p.process(ctx, msgs[i])
			}
		}()
	}
feed:
	for i := range msgs {
		if ctx.Err() != nil {
			// Mark everything not yet picked up as aborted.
			for j := i; j < len(msgs); j++ {
				results[j] = Result{
					MessageID: msgs[j].ID,
					Decision:  model.DecisionAborted,
					Retryable: true,
					Err:       ctx.Err(),
				}
			}
			break feed
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

// process handles a single message and never panics on bad input.
func (p *Processor) process(ctx context.Context, msg Message) Result {
	res := Result{MessageID: msg.ID}

	evt, err := events.Parse([]byte(msg.Body))
	if err != nil {
		switch {
		case errors.Is(err, events.ErrUnsupported):
			res.Decision = model.DecisionSkippedUnsupported
			p.log.Info("skipping unsupported event",
				"message_id", msg.ID, "reason", err)
		default:
			res.Decision = model.DecisionRejectedMalformed
			res.Err = err
			p.log.Error("rejecting malformed message",
				"message_id", msg.ID, "error", err)
		}
		return res
	}

	log := p.log.With("message_id", msg.ID, "event_id", evt.EventID,
		"event", evt.EventName, "account", evt.SourceAccount, "region", evt.Region)

	if evt.ErrorCode != "" {
		res.Decision = model.DecisionSkippedAPIError
		log.Info("skipping failed API call event", "error_code", evt.ErrorCode)
		return res
	}

	environment, ok := p.cfg.EnvironmentFor(evt.SourceAccount)
	if !ok {
		res.Decision = model.DecisionSkippedUnmapped
		log.Warn("source account has no environment mapping; skipping",
			"violation", "unmapped-account")
		return res
	}

	if p.asgManaged(evt) {
		res.Decision = model.DecisionSkippedASG
		log.Info("skipping Auto Scaling managed event")
		return res
	}

	if len(evt.Resources) == 0 {
		res.Decision = model.DecisionSkippedNoResources
		log.Info("event produced no taggable resources")
		return res
	}

	// Dedupe on the EventBridge delivery id, falling back to the CloudTrail
	// event id. The claim is taken before any side effects.
	key := evt.EnvelopeID
	if key == "" {
		key = evt.EventID
	}
	token, state := p.dedup.Begin(key)
	if state != dedup.StateNew {
		res.Decision = model.DecisionSkippedDuplicate
		log.Info("skipping duplicate delivery", "dedupe_state", dedupeState(state))
		return res
	}

	decision, out, err := p.applyEvent(ctx, log, evt, environment)
	if err != nil {
		res.Err = err
		if retry.IsRetryable(err) || errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			// Release the claim so redelivery can process this event again.
			token.Release()
			res.Decision = model.DecisionFailed
			res.Retryable = true
			log.Error("message failed with retryable error", "error", err)
		} else {
			token.Finish()
			res.Decision = model.DecisionFailed
			log.Error("message failed permanently", "error", err)
		}
		return res
	}

	token.Finish()
	res.Decision = decision
	res.Violations = out.violations
	res.Conflicts = out.conflicts
	return res
}

// outcome carries the aggregated result of processing one event's resources.
type outcome struct {
	violations []model.Violation
	conflicts  []model.Conflict
}

// applyEvent tags (or plans tags for) every resource in the event and
// aggregates the per-resource outcomes into one decision.
func (p *Processor) applyEvent(ctx context.Context, log *slog.Logger, evt model.Event, environment string) (model.Decision, outcome, error) {
	createdBy := identity.CreatedBy(evt.Caller)

	desired := map[string]string{
		"createdby":   createdBy,
		"environment": environment,
	}
	if v := evt.RequestTags["managedby"]; v != "" {
		desired["managedby"] = v
	} else if p.cfg.DefaultManagedBy != "" {
		desired["managedby"] = p.cfg.DefaultManagedBy
	}

	var (
		tagged, planned, compliant, missing, asgSkipped int
		violations                                      []model.Violation
		conflicts                                       []model.Conflict
		firstErr                                        error
	)

	for _, res := range evt.Resources {
		if ctx.Err() != nil {
			return "", outcome{}, ctx.Err()
		}
		client, err := p.factory.Client(ctx, evt.SourceAccount, evt.Region)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("resolving tag client for %s/%s: %w", evt.SourceAccount, evt.Region, err)
			}
			continue
		}
		current, err := client.CurrentTags(ctx, res)
		if err != nil {
			if errors.Is(err, tagger.ErrNotFound) {
				missing++
				log.Warn("resource no longer exists; acknowledging",
					"resource", res.ID, "type", res.Type)
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("reading tags for %s: %w", res.ID, err)
			}
			continue
		}

		// Defense in depth: even if the event did not carry the marker (e.g.
		// tags applied after launch), never touch ASG-managed resources.
		if p.hasMarkers(current) {
			asgSkipped++
			log.Info("skipping Auto Scaling managed resource", "resource", res.ID)
			continue
		}

		plan := p.policy.Plan(res.ID, desired, current)
		violations = append(violations, plan.Violations...)
		conflicts = append(conflicts, plan.Conflicts...)
		for _, c := range plan.Conflicts {
			log.Warn("tag conflict",
				"resource", res.ID, "tag", c.Tag,
				"existing", c.Existing, "desired", c.Desired,
				"resolution", c.Resolution)
		}
		for _, v := range plan.Violations {
			log.Error("tag policy violation",
				"resource", res.ID, "code", v.Code, "message", v.Message)
		}

		if p.cfg.DryRun {
			if plan.HasChanges() {
				planned++
				log.Info("dry-run: planned tag changes",
					"resource", res.ID, "adds", len(plan.Adds), "updates", len(plan.Updates))
			} else {
				compliant++
			}
			continue
		}

		if !plan.HasChanges() {
			compliant++
			continue
		}
		if err := client.ApplyTags(ctx, res, plan.ApplyTags()); err != nil {
			if errors.Is(err, tagger.ErrNotFound) {
				missing++
				log.Warn("resource disappeared before tagging; acknowledging",
					"resource", res.ID)
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("applying tags to %s: %w", res.ID, err)
			}
			continue
		}
		tagged++
		log.Info("applied tags",
			"resource", res.ID, "type", res.Type,
			"adds", len(plan.Adds), "updates", len(plan.Updates))
	}

	if firstErr != nil {
		return "", outcome{violations: violations, conflicts: conflicts}, firstErr
	}

	// Aggregate: any tagged/planned work wins; all-missing is a permanent
	// resource-missing outcome; all-ASG is a skip; everything else is
	// compliant.
	out := outcome{violations: violations, conflicts: conflicts}
	switch {
	case tagged > 0:
		return model.DecisionTagged, out, nil
	case planned > 0:
		return model.DecisionPlanned, out, nil
	case missing == len(evt.Resources):
		return model.DecisionResourceMissing, out, nil
	case asgSkipped == len(evt.Resources):
		return model.DecisionSkippedASG, out, nil
	default:
		return model.DecisionCompliant, out, nil
	}
}

// asgManaged reports whether the event or any of its resources carry an
// Auto Scaling / Elastic Beanstalk marker tag. ASG-managed instances belong
// to the scaling group's lifecycle, so the pipeline must not touch them.
func (p *Processor) asgManaged(evt model.Event) bool {
	if p.hasMarkers(evt.RequestTags) {
		return true
	}
	for _, res := range evt.Resources {
		if p.hasMarkers(res.Tags) {
			return true
		}
	}
	return false
}

// hasMarkers reports whether any configured ASG/EB marker tag is present.
func (p *Processor) hasMarkers(tags map[string]string) bool {
	for _, marker := range p.cfg.ASGTagMarkers {
		if _, ok := tags[marker]; ok {
			return true
		}
	}
	return false
}

// dedupeState renders dedupe states for structured logs.
func dedupeState(s dedup.State) string {
	switch s {
	case dedup.StateNew:
		return "new"
	case dedup.StateInFlight:
		return "in-flight"
	case dedup.StateDone:
		return "done"
	default:
		return "unknown"
	}
}

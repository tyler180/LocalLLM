// Package handler implements the SQS-triggered Lambda handler for the tag
// compliance pipeline. It parses CloudTrail events, plans tag changes, and
// applies them with bounded concurrency, partial batch failure reporting and
// cancellation support.
package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"github.com/example/tag-compliance-pipeline/internal/config"
	ctevents "github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// Processor is the handler's dependency surface; injectable for tests.
type Processor struct {
	Cfg     *config.Config
	Log     *slog.Logger
	Planner *tagger.Planner
	Applier *tagger.Applier
	// Client performs Describe/CreateTags against AWS (or fakes in tests).
	Client tagger.ResourceClient
}

// HandleBatch processes one SQS batch and returns only the messageIDs that
// failed and should be retried (SQS reportBatchItemFailures semantics).
//
// Semantics:
//   - Malformed / unparseable messages: logged, NOT retried.
//   - Events not managed by this pipeline: skipped silently.
//   - Missing resources: logged, NOT retried.
//   - Throttling: retried in-process up to Cfg.MaxAttempts, then batch item fails.
//   - Context cancellation: unfinished items are reported as failures so SQS
//     redelivers them after the invocation ends.
func (p *Processor) HandleBatch(ctx context.Context, batch events.SQSEvent) (events.SQSEventResponse, error) {
	log := p.Log
	var (
		mu       sync.Mutex
		failures []events.SQSBatchItemFailure
	)
	report := func(id, reason string) {
		mu.Lock()
		failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: id})
		mu.Unlock()
		log.Info("batch_item_failed", "messageId", id, "reason", reason)
	}

	sem := make(chan struct{}, p.Cfg.MaxConcurrency)
	var wg sync.WaitGroup

	for _, msg := range batch.Records {
		if err := ctx.Err(); err != nil {
			// Cancellation: everything not yet processed is reported for retry.
			report(msg.MessageId, "cancelled")
			continue
		}
		msg := msg
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := p.processOne(ctx, msg); err != nil {
				report(msg.MessageId, err.Error())
			}
		}()
	}
	wg.Wait()

	return events.SQSEventResponse{BatchItemFailures: failures}, nil
}

// StartLambda wires the processor into the Lambda runtime.
func StartLambda(p *Processor) {
	lambda.Start(func(ctx context.Context, batch events.SQSEvent) (events.SQSEventResponse, error) {
		return p.HandleBatch(ctx, batch)
	})
}

// processOne handles a single SQS message end-to-end.
// Returned errors are retriable batch failures; nil means "done, do not retry".
func (p *Processor) processOne(ctx context.Context, msg events.SQSMessage) error {
	ev, err := ctevents.Parse(msg.Body)
	if err != nil {
		p.Log.Info("skip_malformed_message", "messageId", msg.MessageId, "error", err.Error())
		return nil // malformed: poison message, no retry
	}
	if ev == nil {
		return nil // not an event we manage
	}
	log := p.Log.With("eventId", ev.EventID, "eventName", ev.EventName,
		"account", ev.AccountID, "region", ev.Region)

	kind, err := kindFor(ev.EventType)
	if err != nil {
		log.Info("unsupported_event", "error", err.Error())
		return nil
	}

	// Resolve the principal we act as: the Lambda's own account uses its
	// execution role; other accounts require an allowlisted cross-account role.
	account := ev.AccountID
	roleARN := ""
	if account != p.Cfg.LambdaAccountID {
		role, ok := p.Cfg.RoleForAccount(account)
		if !ok {
			log.Info("no_cross_account_role", "account", account)
			return nil // not authorized to act here; not a processing error
		}
		roleARN = role
	}

	// Describe current state (missing resource -> skip, no retry).
	existing := map[string]*tagger.TaggedResource{}
	autoscaling := map[string]bool{}
	for _, id := range ev.ResourceIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := p.Client.Describe(ctx, account, roleARN, ev.Region, kind, id)
		if err != nil {
			if errors.Is(err, tagger.ErrResourceNotFound) {
				log.Info("resource_not_found", "resourceId", id)
				continue
			}
			if tagger.IsRetriable(err) {
				return err // retriable: report item failure so SQS redelivers
			}
			return fmt.Errorf("describe %s: %w", id, err)
		}
		existing[id] = res
		if kind == tagger.KindEC2Instance && isAutoScalingManaged(res) {
			autoscaling[id] = true
		}
	}

	plans := p.Planner.PlanFor(ev, kind, existing, autoscaling)
	for _, pl := range plans {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case pl.Skipped:
			log.Info("skip_resource", "resourceId", pl.ResourceID, "reason", pl.SkipReason)
		case len(pl.Conflicts) > 0:
			log.Info("tag_conflict_reported", "resourceId", pl.ResourceID,
				"conflicts", formatTags(pl.Conflicts))
		}
		res := p.Applier.Apply(ctx, account, roleARN, ev.Region, kind, pl)
		if res.Err != nil {
			if errors.Is(res.Err, context.Canceled) || errors.Is(res.Err, context.DeadlineExceeded) {
				return res.Err
			}
			if tagger.IsRetriable(res.Err) {
				return res.Err // exhausted retries on throttling
			}
			log.Info("apply_failed_nonretriable", "resourceId", pl.ResourceID, "error", res.Err.Error())
			continue // non-retriable apply failure: logged, item not failed
		}
		if res.DryRun {
			log.Info("dry_run_would_apply", "resourceId", pl.ResourceID, "tags", formatTags(res.Applied))
		} else {
			log.Info("tags_applied", "resourceId", pl.ResourceID, "tags", formatTags(res.Applied))
		}
	}
	return nil
}

func formatTags(tags []tagger.Tag) string {
	out := ""
	for i, t := range tags {
		if i > 0 {
			out += ","
		}
		out += t.Key + "=" + t.Value
	}
	return out
}

func kindFor(et ctevents.EventType) (tagger.ResourceKind, error) {
	switch et {
	case ctevents.EventRunInstances:
		return tagger.KindEC2Instance, nil
	case ctevents.EventCreateVolume:
		return tagger.KindEC2Volume, nil
	case ctevents.EventCreateDBInstance:
		return tagger.KindRDSDB, nil
	default:
		return "", fmt.Errorf("unknown event type %q", et)
	}
}

func isAutoScalingManaged(res *tagger.TaggedResource) bool {
	if res == nil {
		return false
	}
	for _, t := range res.Tags {
		if t.Key == "aws:autoscaling:groupName" && t.Value != "" {
			return true
		}
	}
	return false
}

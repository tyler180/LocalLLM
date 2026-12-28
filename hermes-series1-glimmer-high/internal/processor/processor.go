// Package processor applies tag compliance to resources described by
// CloudTrail events in an SQS batch, with partial batch failure reporting.
package processor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance/internal/client"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/event"
	"github.com/example/tag-compliance/internal/tags"
)

// Factory builds a ResourceClient for the account/region of an event.
// Production implementation enforces the cross-account allowlist and
// AssumeRole; tests inject fakes.
type Factory func(ctx context.Context, accountID, region string) (client.ResourceClient, error)

type Processor struct {
	cfg     *config.Config
	factory Factory
	log     *slog.Logger

	mu       sync.Mutex
	seen     map[string]struct{} // completed dedup keys
	inFlight map[string]struct{} // reserved dedup keys
}

func New(cfg *config.Config, factory Factory, log *slog.Logger) *Processor {
	if log == nil {
		log = slog.Default()
	}
	return &Processor{
		cfg:      cfg,
		factory:  factory,
		log:      log,
		seen:     map[string]struct{}{},
		inFlight: map[string]struct{}{},
	}
}

// Process handles one SQS batch. Every message is processed independently
// with at most cfg.MaxConcurrency (<=5) in flight. The returned
// SQSEventResponse lists only the MessageIds that failed, so the
// Lambda event source mapping with ReportBatchItemFailures will delete the
// successful messages and retry only the failures. Skips (unsupported
// events, ASG-managed instances, unmapped accounts, duplicates, error
// events) are successes. A whole-batch error is returned only when the
// context is cancelled before processing can complete.
func (p *Processor) Process(ctx context.Context, batch events.SQSEvent) (events.SQSEventResponse, error) {
	if err := ctx.Err(); err != nil {
		// Cancelled before any work: report every record failed so SQS
		// redelivers the whole batch.
		failures := make([]events.SQSBatchItemFailure, 0, len(batch.Records))
		for _, rec := range batch.Records {
			failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
		}
		return events.SQSEventResponse{BatchItemFailures: failures}, err
	}
	type result struct {
		index  int
		failed bool
	}
	results := make([]result, len(batch.Records))
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var wg sync.WaitGroup

	for i, rec := range batch.Records {
		if err := ctx.Err(); err != nil {
			// Mark this and all remaining records failed, stop launching.
			for j := i; j < len(batch.Records); j++ {
				results[j] = result{index: j, failed: true}
			}
			break
		}
		wg.Add(1)
		go func(idx int, rec events.SQSMessage) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = result{index: idx, failed: true}
				return
			}
			if err := p.processMessage(ctx, rec); err != nil {
				p.log.Warn("message failed", "message_id", rec.MessageId, "error", err.Error())
				results[idx] = result{index: idx, failed: true}
			} else {
				results[idx] = result{index: idx, failed: false}
			}
		}(i, rec)
	}
	wg.Wait()

	var failures []events.SQSBatchItemFailure
	for _, r := range results {
		if r.failed {
			failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: batch.Records[r.index].MessageId})
		}
	}
	sort.Slice(failures, func(a, b int) bool {
		return indexOf(batch.Records, failures[a].ItemIdentifier) < indexOf(batch.Records, failures[b].ItemIdentifier)
	})
	return events.SQSEventResponse{BatchItemFailures: failures}, nil
}

func indexOf(records []events.SQSMessage, id string) int {
	for i, r := range records {
		if r.MessageId == id {
			return i
		}
	}
	return len(records)
}

func (p *Processor) processMessage(ctx context.Context, rec events.SQSMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ev, err := event.Parse([]byte(rec.Body))
	if err != nil {
		if errors.Is(err, event.ErrUnsupportedEvent) {
			p.log.Info("skipping unsupported event", "message_id", rec.MessageId, "body_error", err.Error())
			return nil
		}
		return fmt.Errorf("parse event: %w", err)
	}
	if ev.ErrorCode != "" {
		p.log.Info("skipping failed API event", "message_id", rec.MessageId, "event_name", ev.EventName, "error_code", ev.ErrorCode)
		return nil
	}
	if _, ok := p.cfg.EnvironmentFor(ev.SourceAccount); !ok {
		p.log.Warn("skipping unmapped account", "message_id", rec.MessageId, "account", ev.SourceAccount)
		return nil
	}
	desired, err := tags.Desired(p.cfg, ev)
	if err != nil {
		return fmt.Errorf("desired tags: %w", err)
	}

	// Reserve a dedup key before touching AWS so concurrent duplicates of
	// the same event+resource collapse to a single tagging attempt.
	key := dedupKey(ev)
	p.mu.Lock()
	if _, dup := p.seen[key]; dup {
		p.mu.Unlock()
		p.log.Info("duplicate event skipped", "message_id", rec.MessageId, "event_id", ev.EventID, "resource_kind", ev.ResourceKind, "resource_ids", ev.ResourceIDs)
		return nil
	}
	if _, dup := p.inFlight[key]; dup {
		p.mu.Unlock()
		p.log.Info("duplicate event skipped (in flight)", "message_id", rec.MessageId, "event_id", ev.EventID)
		return nil
	}
	p.inFlight[key] = struct{}{}
	p.mu.Unlock()

	err = p.apply(ctx, ev, desired)
	if err != nil {
		p.mu.Lock()
		delete(p.inFlight, key)
		p.mu.Unlock()
		return err
	}
	p.mu.Lock()
	delete(p.inFlight, key)
	p.seen[key] = struct{}{}
	p.mu.Unlock()
	return nil
}

func dedupKey(ev *event.ParsedEvent) string {
	return strings.Join([]string{ev.EventID, ev.EventSource, ev.EventName, ev.ResourceKind, strings.Join(ev.ResourceIDs, ",")}, "|")
}

func (p *Processor) apply(ctx context.Context, ev *event.ParsedEvent, desired map[string]string) error {
	rc, err := p.factory(ctx, ev.SourceAccount, ev.Region)
	if err != nil {
		return fmt.Errorf("client factory: %w", err)
	}
	switch ev.ResourceKind {
	case "instance":
		return p.applyInstances(ctx, rc, ev, desired)
	case "volume":
		return p.applyVolume(ctx, rc, ev, desired)
	case "dbinstance":
		return p.applyDBInstance(ctx, rc, ev, desired)
	default:
		return fmt.Errorf("unknown resource kind %q", ev.ResourceKind)
	}
}

func (p *Processor) applyInstances(ctx context.Context, rc client.ResourceClient, ev *event.ParsedEvent, desired map[string]string) error {
	for _, id := range ev.ResourceIDs {
		existing, isASG, err := rc.GetInstanceTags(ctx, id)
		if err != nil {
			return fmt.Errorf("describe instance %s: %w", id, err)
		}
		if isASG {
			p.log.Info("skipping Auto Scaling managed instance", "instance_id", id, "event_id", ev.EventID, "account", ev.SourceAccount, "region", ev.Region)
			continue
		}
		toApply, conflicts := tags.Plan(existing, desired)
		logAttrs := []any{"instance_id", id, "event_id", ev.EventID, "account", ev.SourceAccount, "region", ev.Region, "conflicts", conflicts}
		if len(toApply) == 0 {
			p.log.Info("no tag changes needed", append(logAttrs, "dry_run", p.cfg.DryRun)...)
			continue
		}
		if p.cfg.DryRun {
			p.log.Info("dry-run: would apply tags", append(logAttrs, "would_apply", toApply)...)
			continue
		}
		if err := rc.TagInstances(ctx, []string{id}, toApply); err != nil {
			return fmt.Errorf("tag instance %s: %w", id, err)
		}
		p.log.Info("applied tags", append(logAttrs, "applied", toApply)...)
	}
	return nil
}

func (p *Processor) applyVolume(ctx context.Context, rc client.ResourceClient, ev *event.ParsedEvent, desired map[string]string) error {
	for _, id := range ev.ResourceIDs {
		existing, err := rc.GetVolumeTags(ctx, id)
		if err != nil {
			return fmt.Errorf("describe volume %s: %w", id, err)
		}
		toApply, conflicts := tags.Plan(existing, desired)
		if len(toApply) == 0 {
			p.log.Info("no tag changes needed", "volume_id", id, "event_id", ev.EventID, "conflicts", conflicts)
			continue
		}
		if p.cfg.DryRun {
			p.log.Info("dry-run: would apply tags", "volume_id", id, "event_id", ev.EventID, "would_apply", toApply, "conflicts", conflicts)
			continue
		}
		if err := rc.TagVolume(ctx, id, toApply); err != nil {
			return fmt.Errorf("tag volume %s: %w", id, err)
		}
		p.log.Info("applied tags", "volume_id", id, "event_id", ev.EventID, "applied", toApply, "conflicts", conflicts)
	}
	return nil
}

func (p *Processor) applyDBInstance(ctx context.Context, rc client.ResourceClient, ev *event.ParsedEvent, desired map[string]string) error {
	for _, id := range ev.ResourceIDs {
		existing, arn, err := rc.GetDBInstanceTags(ctx, id)
		if err != nil {
			return fmt.Errorf("describe db instance %s: %w", id, err)
		}
		toApply, conflicts := tags.Plan(existing, desired)
		if len(toApply) == 0 {
			p.log.Info("no tag changes needed", "db_instance", id, "event_id", ev.EventID, "conflicts", conflicts)
			continue
		}
		if p.cfg.DryRun {
			p.log.Info("dry-run: would apply tags", "db_instance", id, "event_id", ev.EventID, "would_apply", toApply, "conflicts", conflicts)
			continue
		}
		if err := rc.TagDBInstance(ctx, id, arn, toApply); err != nil {
			return fmt.Errorf("tag db instance %s: %w", id, err)
		}
		p.log.Info("applied tags", "db_instance", id, "event_id", ev.EventID, "applied", toApply, "conflicts", conflicts)
	}
	return nil
}

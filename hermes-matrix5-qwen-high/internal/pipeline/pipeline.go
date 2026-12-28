// Package pipeline implements the SQS batch handler: parsing, dedup,
// concurrency bounding, cancellation, retries with backoff, partial batch
// failure reporting and structured logging for the tag compliance flow.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"github.com/example/tag-compliance-pipeline/internal/cloudtrail"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/policy"
)

// Processor handles SQS batches end to end.
type Processor struct {
	factory awsapi.ClientFactory
	cfg     *config.Config
	log     *slog.Logger
	dedup   *Dedup

	// Test seams.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

// New builds a Processor.
func New(cfg *config.Config, factory awsapi.ClientFactory, log *slog.Logger) *Processor {
	if log == nil {
		log = slog.Default()
	}
	return &Processor{
		factory: factory,
		cfg:     cfg,
		log:     log,
		dedup:   NewDedup(cfg.DedupTTL, time.Now),
		now:     time.Now,
		sleep:   sleepContext,
	}
}

// Handler is the Lambda entry point. It returns partial batch failures so
// only messages that genuinely need redelivery are retried.
func (p *Processor) Handler(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	resp := events.SQSEventResponse{}
	if len(sqsEvent.Records) == 0 {
		return resp, nil
	}

	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	results := make(chan result, len(sqsEvent.Records))

	for _, rec := range sqsEvent.Records {
		if ctx.Err() != nil {
			// Already cancelled: fail everything back to the queue.
			results <- result{messageID: rec.MessageId, err: ctx.Err()}
			continue
		}
		wg.Add(1)
		go func(rec events.SQSMessage) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results <- result{messageID: rec.MessageId, err: ctx.Err()}
				return
			}
			err := p.processMessage(ctx, rec.Body)
			if err != nil && ctx.Err() != nil {
				err = fmt.Errorf("%w (also cancelled: %v)", err, ctx.Err())
			}
			results <- result{messageID: rec.MessageId, err: err}
		}(rec)
	}

	wg.Wait()
	close(results)

	for r := range results {
		if r.err != nil {
			p.log.Error("message processing failed; requesting redelivery",
				"message_id", r.messageID, "error", r.err)
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{
				ItemIdentifier: r.messageID,
			})
		}
	}
	return resp, nil
}

type result struct {
	messageID string
	err       error
}

// processMessage handles one SQS message body. Returning nil acknowledges
// the message (applied, skipped, or malformed); returning an error causes
// the message id to be reported as a batch item failure.
func (p *Processor) processMessage(ctx context.Context, body string) error {
	raw := []byte(body)
	ev, err := cloudtrail.Parse(raw)
	if err != nil {
		switch {
		case errors.Is(err, cloudtrail.ErrUnsupportedEvent):
			p.log.Info("skipping unsupported event", "error", err)
			return nil
		case errors.Is(err, cloudtrail.ErrFailedEvent):
			// The API call failed, so no resource exists to tag.
			p.log.Info("skipping failed API call event", "error", err)
			return nil
		default:
			// Malformed JSON: retrying will never help. Acknowledge and
			// log loudly so it can be alerted on / inspected in DLQ-adjacent
			// tooling if desired.
			p.log.Error("malformed message acknowledged without retry", "error", err)
			return nil
		}
	}

	log := p.log.With(
		"event_id", ev.EventID,
		"event_name", ev.EventName,
		"event_time", ev.EventTime,
		"caller_type", ev.UserIdentity.Type,
	)

	if p.dedup.AlreadyProcessed(ev.EventID) {
		log.Info("duplicate event already processed; skipping")
		return nil
	}

	account := ev.AccountID()
	region := ev.AWSRegion
	if account == "" || region == "" {
		log.Warn("cannot resolve account or region from event; skipping",
			"account", account, "region", region)
		return nil
	}
	log = log.With("account", account, "region", region)

	env, ok := p.cfg.AccountEnv[account]
	if !ok {
		log.Warn("account has no environment mapping; skipping (add to TAG_ACCOUNT_ENV_MAP to enforce)")
		return nil
	}

	if cloudtrail.ASGManaged(ev) {
		log.Info("skipping Auto Scaling managed resource")
		return nil
	}

	resources := resourcesFor(ev)
	if len(resources) == 0 {
		log.Warn("event contains no taggable resources; skipping")
		return nil
	}

	createdBy := policy.CreatedBy(ev.UserIdentity)
	desired := policy.BuildDesired(env, p.cfg.ManagedBy, createdBy)

	store, err := p.factory.StoreFor(ctx, account, region)
	if err != nil {
		if errors.Is(err, awsapi.ErrUnsupportedAccount) {
			log.Warn("account not allowlisted for cross-account tagging; skipping", "error", err)
			return nil
		}
		// Role assumption failure may be transient (STS throttling etc.).
		return err
	}

	anyApplied := false
	var failures []error
	for _, res := range resources {
		action, err := p.processResource(ctx, log, store, res.kind, res.id, desired)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", res.id, err))
			continue
		}
		if action == "applied" || action == "planned" {
			anyApplied = true
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	p.dedup.MarkProcessed(ev.EventID)
	log.Info("event processed",
		"resources", len(resources),
		"changed", anyApplied,
		"dry_run", p.cfg.DryRun)
	return nil
}

// processResource plans and (unless dry-run) applies required tags for one
// resource, retrying transient failures with exponential backoff + jitter.
func (p *Processor) processResource(
	ctx context.Context,
	log *slog.Logger,
	store awsapi.TagStore,
	kind awsapi.ResourceKind,
	id string,
	desired map[string]string,
) (string, error) {
	maxAttempts := p.cfg.MaxRetries + 1
	for attempt := 0; ; attempt++ {
		existing, err := store.DescribeTags(ctx, kind, id)
		if err != nil {
			if errors.Is(err, awsapi.ErrResourceMissing) {
				log.Warn("resource missing; acknowledging without retry",
					"resource_id", id, "kind", kind)
				return "skipped-missing", nil
			}
			if awsapi.IsTransient(err) && attempt < maxAttempts-1 && p.backoffSleep(ctx, attempt) == nil {
				log.Warn("transient describe failure; retrying",
					"resource_id", id, "attempt", attempt+1, "error", err)
				continue
			}
			return "", err
		}

		existingMap := make(map[string]string, len(existing))
		for _, t := range existing {
			existingMap[t.Key] = t.Value
		}
		plan := policy.PlanTags(existingMap, desired)

		for _, c := range plan.Conflicts {
			log.Warn("tag conflict: existing value preserved",
				"resource_id", id,
				"tag_key", c.Key,
				"existing", c.Existing,
				"desired", c.Desired)
		}

		if len(plan.Add) == 0 {
			return "no-op", nil
		}
		if p.cfg.DryRun {
			add := make(map[string]string, len(plan.Add))
			for k, v := range plan.Add {
				add[k] = v
			}
			log.Info("dry-run: would add tags", "resource_id", id, "tags", add)
			return "planned", nil
		}

		toAdd := make([]awsapi.Tag, 0, len(plan.Add))
		for k, v := range plan.Add {
			toAdd = append(toAdd, awsapi.Tag{Key: k, Value: v})
		}
		if err := store.AddTags(ctx, kind, id, toAdd); err != nil {
			if errors.Is(err, awsapi.ErrResourceMissing) {
				log.Warn("resource disappeared mid-processing; acknowledging",
					"resource_id", id)
				return "skipped-missing", nil
			}
			if awsapi.IsTransient(err) && attempt < maxAttempts-1 && p.backoffSleep(ctx, attempt) == nil {
				log.Warn("transient add failure; retrying",
					"resource_id", id, "attempt", attempt+1, "error", err)
				continue
			}
			return "", err
		}
		log.Info("applied required tags", "resource_id", id, "added", len(toAdd))
		return "applied", nil
	}
}

// backoffSleep sleeps for base * 2^attempt (+ up to 25% jitter), returning
// ctx.Err() if cancelled or the deadline fires first. A nil return means the
// caller may retry.
func (p *Processor) backoffSleep(ctx context.Context, attempt int) error {
	d := p.cfg.RetryBaseBackoff * (1 << uint(attempt))
	if d <= 0 {
		d = time.Millisecond
	}
	jitter := time.Duration(rand.Int63n(int64(d)/4 + 1))
	return p.sleep(ctx, d+jitter)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// resourceRef is a taggable resource within an event.
type resourceRef struct {
	kind awsapi.ResourceKind
	id   string
}

// resourcesFor maps a parsed event onto taggable resources.
func resourcesFor(ev *cloudtrail.Event) []resourceRef {
	kind := awsapi.KindEC2
	if ev.EventName == cloudtrail.EventCreateDBInstance {
		kind = awsapi.KindRDS
	}
	ids := ev.ResourceIDs()
	out := make([]resourceRef, 0, len(ids))
	for _, id := range ids {
		out = append(out, resourceRef{kind: kind, id: id})
	}
	return out
}

// Dedup is a TTL-bounded, concurrency-safe record of processed event IDs.
// It is best-effort (per container, in-memory): Lambda containers are
// recycled and SQS is at-least-once, so idempotent tagging (plan diffs
// against existing tags) is the real safety net; dedup just avoids repeat
// work for bursts of redelivered messages.
type Dedup struct {
	mu   sync.Mutex
	ttl  time.Duration
	now  func() time.Time
	seen map[string]time.Time
}

// NewDedup builds a Dedup with the given TTL and clock.
func NewDedup(ttl time.Duration, now func() time.Time) *Dedup {
	return &Dedup{ttl: ttl, now: now, seen: map[string]time.Time{}}
}

// AlreadyProcessed reports whether the event ID was marked within the TTL.
func (d *Dedup) AlreadyProcessed(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	ts, ok := d.seen[id]
	return ok && d.now().Sub(ts) < d.ttl
}

// MarkProcessed records the event ID, pruning expired entries when the
// map grows large.
func (d *Dedup) MarkProcessed(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen[id] = d.now()
	if len(d.seen) > 4096 {
		cutoff := d.now().Add(-d.ttl)
		for k, ts := range d.seen {
			if ts.Before(cutoff) {
				delete(d.seen, k)
			}
		}
	}
}

// EnvelopeDetail extracts the CloudTrail document from an EventBridge
// envelope, if present. Exported for tests/tooling.
func EnvelopeDetail(body []byte) ([]byte, error) {
	var probe struct {
		Detail json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal(body, &probe); err != nil || len(probe.Detail) == 0 {
		return body, nil
	}
	return probe.Detail, nil
}

// Shorten trims a string for logging (used for long message bodies).
func Shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + strings.TrimSuffix("...", "")
}

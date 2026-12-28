// Package handler orchestrates one SQS batch: parse each EventBridge
// message, evaluate tag compliance, remediate via the Tagger (or log in
// dry-run), and report partial batch failures so only failed messages are
// retried / sent to the DLQ.
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	awsevents "github.com/aws/aws-lambda-go/events"
	"golang.org/x/sync/errgroup"

	"tagcompliance/internal/awsapi"
	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/policy"
)

// BatchResult is what the Lambda returns to the SQS event source mapping.
type BatchResult struct {
	BatchItemFailures []awsevents.SQSBatchItemFailure
}

// Handler processes batches.
type Handler struct {
	cfg   config.Config
	eval  policy.Evaluator
	tags  awsapi.Tagger
	log   *slog.Logger
	clock func() time.Time
	// sleep is injectable for tests.
	sleep func(ctx context.Context, d time.Duration) error
	// mu guards the dedup cache.
	mu    sync.Mutex
	seen  map[string]time.Time
	dedup time.Duration
}

// New builds a Handler.
func New(cfg config.Config, t awsapi.Tagger, log *slog.Logger) *Handler {
	return &Handler{
		cfg: cfg,
		eval: policy.Evaluator{
			AccountEnv:       cfg.AccountEnv,
			RequiredTags:     cfg.RequiredTags,
			ManagedByDefault: cfg.ManagedByDefault,
			AllowedRoleARNs:  cfg.AllowedRoleARNs,
		},
		tags:  t,
		log:   log,
		clock: time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
		seen:  map[string]time.Time{},
		dedup: 10 * time.Minute,
	}
}

// resourceKey identifies a (resource, action) pair for dedup.
func resourceKey(account, region, resourceID string) string {
	return account + "|" + region + "|" + resourceID
}

// isDuplicate reports whether this resource was already processed within the
// dedup window. Concurrent duplicate deliveries are serialized by the mutex,
// so at most one of them performs the work.
func (h *Handler) isDuplicate(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	if ts, ok := h.seen[key]; ok && now.Sub(ts) < h.dedup {
		return true
	}
	h.seen[key] = now
	// Opportunistic prune to keep the cache bounded in long-lived warm
	// containers (SQS redelivery of the same message reuses the same
	// container only briefly; this is best-effort).
	if len(h.seen) > 4096 {
		for k, ts := range h.seen {
			if now.Sub(ts) >= h.dedup {
				delete(h.seen, k)
			}
		}
	}
	return false
}

// Handle processes one SQS batch and returns per-message failures.
// It never returns a top-level error for individual message problems; those
// become BatchItemFailures so SQS retries only those messages.
func (h *Handler) Handle(ctx context.Context, batch awsevents.SQSEvent) (BatchResult, error) {
	var (
		mu       sync.Mutex
		failures []awsevents.SQSBatchItemFailure
	)
	addFailure := func(messageID, reason string) {
		mu.Lock()
		defer mu.Unlock()
		failures = append(failures, awsevents.SQSBatchItemFailure{ItemIdentifier: messageID})
		h.log.Error("message failed", "messageId", messageID, "reason", reason)
	}

	// Parse all messages first (cheap, sequential) so malformed JSON is
	// reported immediately and deterministically.
	type parsed struct {
		msg awsevents.SQSMessage
		evt *events.CloudTrailEvent
	}
	var items []parsed
	for _, msg := range batch.Records {
		evt, err := events.Parse([]byte(msg.Body))
		if err != nil {
			// Malformed message: not retryable, straight to DLQ.
			h.log.Error("malformed message", "messageId", msg.MessageId, "error", err)
			addFailure(msg.MessageId, "malformed message: "+err.Error())
			continue
		}
		items = append(items, parsed{msg: msg, evt: evt})
	}

	// Bound concurrency to cfg.MaxConcurrency (<= 5).
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(h.cfg.MaxConcurrency)

	for _, it := range items {
		it := it
		g.Go(func() error {
			if err := h.processOne(gctx, it.msg, it.evt); err != nil {
				addFailure(it.msg.MessageId, err.Error())
			}
			return nil // never abort siblings; partial failure reporting
		})
	}

	if err := g.Wait(); err != nil {
		return BatchResult{}, fmt.Errorf("batch wait: %w", err)
	}

	h.log.Info("batch processed",
		"total", len(batch.Records),
		"failures", len(failures),
		"dryRun", h.cfg.DryRun,
	)
	return BatchResult{BatchItemFailures: failures}, nil
}

// processOne handles a single parsed message. Errors returned here become
// batch item failures.
func (h *Handler) processOne(ctx context.Context, msg awsevents.SQSMessage, evt *events.CloudTrailEvent) error {
	results := h.eval.Evaluate(evt)
	if len(results) == 0 {
		return nil
	}

	var lastErr error
	for _, res := range results {
		d := res.Decision
		attrs := []any{
			"messageId", msg.MessageId,
			"event", evt.EventName,
			"account", d.AccountID,
			"region", d.Region,
			"resourceId", d.ResourceID,
			"resourceType", d.ResourceType,
			"status", string(d.Status),
			"createdby", d.CreatedBy,
		}

		switch d.Status {
		case policy.StatusSkipped:
			h.log.Info("skipped", append(attrs, "reason", d.SkipReason)...)
			continue

		case policy.StatusCompliant:
			h.log.Info("compliant", attrs...)
			continue

		case policy.StatusConflict:
			// Report only; never overwrite an existing conflicting value.
			h.log.Warn("tag conflict", append(attrs,
				"conflicts", d.Conflicts,
				"action", "none-reported-only",
			)...)
			continue

		case policy.StatusRemediate:
			// Compute the delta against live tags so we never clobber tags
			// added after creation and skip work for already-correct tags.
			missing := d.Missing
			tagsToApply := map[string]string{}
			for _, key := range missing {
				if v, ok := d.Enforced[key]; ok {
					tagsToApply[key] = v
				}
			}

			key := resourceKey(d.AccountID, d.Region, d.ResourceID)
			if h.isDuplicate(key) {
				h.log.Info("duplicate delivery suppressed", append(attrs, "action", "none-dedup")...)
				continue
			}

			if h.cfg.DryRun {
				h.log.Info("dry-run: would apply tags", append(attrs,
					"tags", tagsToApply,
				)...)
				continue
			}

			service := awsapi.ResourceKind(d.ResourceType)
			if err := h.applyWithRetry(ctx, service, d, tagsToApply); err != nil {
				lastErr = err
				continue
			}
			h.log.Info("tags applied", append(attrs, "tags", tagsToApply)...)

		default:
			h.log.Warn("unknown status", append(attrs, "status", string(d.Status))...)
		}
	}
	return lastErr
}

// applyWithRetry reads current tags, computes the true delta, applies it, and
// retries retryable (throttling/transient) failures with exponential backoff.
func (h *Handler) applyWithRetry(ctx context.Context, service string, d policy.Decision, tagsToApply map[string]string) error {
	var err error
	for attempt := 0; attempt <= h.cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := awsapi.BackoffDelay(attempt-1, time.Duration(h.cfg.BaseBackoffMS)*time.Millisecond)
			h.log.Warn("retrying tag apply",
				"resourceId", d.ResourceID, "attempt", attempt, "backoff", delay.String(), "error", err)
			if serr := h.sleep(ctx, delay); serr != nil {
				return fmt.Errorf("cancelled during retry backoff: %w", serr)
			}
		}

		current, cerr := h.tags.CurrentTags(ctx, d.AccountID, d.Region, service, d.ResourceID)
		if cerr != nil {
			err = fmt.Errorf("read current tags: %w", cerr)
			if !awsapi.IsRetryable(err) {
				return err // permanent: give up, message goes to DLQ
			}
			continue
		}

		// Delta: only apply tags that are still missing or empty. Never
		// overwrite an existing value (conflicts are report-only).
		delta := map[string]string{}
		for k, v := range tagsToApply {
			if have, ok := current[k]; !ok || have == "" {
				delta[k] = v
			}
		}
		if len(delta) == 0 {
			return nil // already correct (someone else won the race)
		}

		if err = h.tags.AddTags(ctx, d.AccountID, d.Region, service, d.ResourceID, delta); err != nil {
			err = fmt.Errorf("apply tags: %w", err)
			if !awsapi.IsRetryable(err) {
				return err
			}
			continue
		}
		return nil
	}
	if awsapi.IsThrottle(err) {
		return fmt.Errorf("gave up after %d retries (throttled): %w", h.cfg.MaxRetries, err)
	}
	return err
}

// MarshalBatchResult serializes the result for the Lambda runtime.
func MarshalBatchResult(r BatchResult) ([]byte, error) {
	return json.Marshal(r)
}

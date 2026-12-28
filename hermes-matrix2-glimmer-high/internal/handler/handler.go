// Package handler processes an SQS batch of CloudTrail events delivered
// via EventBridge, enforces the tag policy, and reports per-message
// failures so the Lambda event source mapping can delete only the
// successfully processed messages (partial batch failure reporting).
//
// Semantics:
//   - Concurrency is bounded to 5 in-flight messages.
//   - Context cancellation stops new work; unprocessed messages are
//     reported as failures so SQS redelivers them.
//   - Dry-run (default) computes and logs plans but never calls a tagger.
//   - Existing valid tags are preserved; conflicts are logged and the
//     message still succeeds (retrying cannot resolve a conflict).
//   - Auto Scaling managed events and unsupported event types succeed as
//     skips. Malformed messages, unknown accounts, allowlist denials and
//     exhausted retryable errors fail the batch item.
//   - Tagging errors classified retryable (throttling, not-found races,
//     5xx) are retried with exponential backoff inside the invocation,
//     then reported as failures for SQS redelivery.
//   - In-memory de-duplication by CloudTrail eventID: a duplicate that
//     arrives while the first copy is in flight waits for it; a duplicate
//     after success is a no-op. This is best-effort only (per-process);
//     idempotency also comes from preserving existing tags.
package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"sync"
	"time"

	"tag-compliance/internal/compliance"
	"tag-compliance/internal/tagging"
)

// Message is one SQS record, decoupled from aws-lambda-go.
type Message struct {
	MessageID string
	Body      string
}

// Failure mirrors events.SQSBatchItemFailure.
type Failure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

const maxConcurrency = 5

// Handler is safe for concurrent use.
type Handler struct {
	cfg      compliance.Config
	tagger   tagging.Tagger
	logger   *slog.Logger
	sleep    func(ctx context.Context, d time.Duration) error
	rand     *rand.Rand
	mu       sync.Mutex
	seen     map[string]struct{}
	inflight map[string]chan struct{}
}

// NewHandler validates cfg and returns a handler. Sleep is injectable for
// tests; pass nil for a context-aware timer.
func NewHandler(cfg compliance.Config, tagger tagging.Tagger, logger *slog.Logger, sleep func(ctx context.Context, d time.Duration) error) (*Handler, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if tagger == nil {
		return nil, errors.New("tagger is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if sleep == nil {
		sleep = sleepWithContext
	}
	return &Handler{
		cfg: cfg, tagger: tagger, logger: logger, sleep: sleep,
		rand: rand.New(rand.NewSource(time.Now().UnixNano())),
		seen: map[string]struct{}{}, inflight: map[string]chan struct{}{},
	}, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ProcessBatch processes messages with at most maxConcurrency in flight
// and returns only the failed message IDs.
func (h *Handler) ProcessBatch(ctx context.Context, messages []Message) []Failure {
	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []Failure

	for _, msg := range messages {
		msg := msg
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failures = append(failures, Failure{ItemIdentifier: msg.MessageID})
				mu.Unlock()
				h.logger.Warn("batch message not processed: context done", "message_id", msg.MessageID, "error", ctx.Err())
				return
			}
			if err := h.processOne(ctx, msg); err != nil {
				mu.Lock()
				failures = append(failures, Failure{ItemIdentifier: msg.MessageID})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Slice(failures, func(i, j int) bool { return failures[i].ItemIdentifier < failures[j].ItemIdentifier })
	return failures
}

func (h *Handler) processOne(ctx context.Context, msg Message) error {
	ev, err := compliance.ParseEvent([]byte(msg.Body))
	if err != nil {
		if errors.Is(err, compliance.ErrUnsupportedEvent) {
			h.logger.Info("skip unsupported event", "message_id", msg.MessageID, "error", err)
			return nil // success: delete from queue, do not redeliver
		}
		h.logger.Warn("malformed message", "message_id", msg.MessageID, "error", err)
		return fmt.Errorf("parse event: %w", err)
	}
	if ev.AutoScaling {
		h.logger.Info("skip autoscaling-managed event", "message_id", msg.MessageID, "event_id", ev.EventID, "event_name", ev.EventName, "account", ev.AccountID, "region", ev.Region)
		return nil
	}
	if ev.Caller == "" {
		h.logger.Warn("no caller identity to derive createdby", "message_id", msg.MessageID, "event_id", ev.EventID)
		return fmt.Errorf("cannot derive createdby for event %s", ev.EventID)
	}
	if err := h.cfg.RequireAllowedRole(ev.AccountID); err != nil {
		h.logger.Warn("source account not allowlisted", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "error", err)
		return err
	}

	// In-flight de-duplication by CloudTrail eventID.
	key := ev.EventID
	if key == "" {
		key = "msg:" + msg.MessageID
	}
	if err := h.claim(ctx, key, msg, ev); err != nil {
		return err
	}
	return nil
}

// claim runs processEvent exactly once per eventID while in flight; a
// concurrent duplicate waits for the first attempt and, on success, is a
// no-op. On failure the waiter proceeds to try again.
func (h *Handler) claim(ctx context.Context, key string, msg Message, ev *compliance.Event) error {
	h.mu.Lock()
	if _, ok := h.seen[key]; ok {
		h.mu.Unlock()
		h.logger.Info("duplicate event skipped", "message_id", msg.MessageID, "event_id", ev.EventID)
		return nil
	}
	if done, ok := h.inflight[key]; ok {
		h.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		h.mu.Lock()
		_, already := h.seen[key]
		h.mu.Unlock()
		if already {
			h.logger.Info("duplicate event skipped", "message_id", msg.MessageID, "event_id", ev.EventID)
			return nil
		}
		// First attempt failed: fall through and try again.
		h.mu.Lock()
		done = make(chan struct{})
		h.inflight[key] = done
		h.mu.Unlock()
		err := h.processEvent(ctx, msg, ev)
		if err == nil {
			h.mu.Lock()
			h.seen[key] = struct{}{}
			delete(h.inflight, key)
			h.mu.Unlock()
		} else {
			h.mu.Lock()
			delete(h.inflight, key)
			h.mu.Unlock()
		}
		close(done)
		return err
	}
	done := make(chan struct{})
	h.inflight[key] = done
	h.mu.Unlock()

	err := h.processEvent(ctx, msg, ev)
	h.mu.Lock()
	if err == nil {
		h.seen[key] = struct{}{}
	}
	delete(h.inflight, key)
	h.mu.Unlock()
	close(done)
	return err
}

func (h *Handler) processEvent(ctx context.Context, msg Message, ev *compliance.Event) error {
	roleARN := h.cfg.AllowedRoleForAccount(ev.AccountID)
	for _, res := range ev.Resources {
		toApply, conflicts, err := compliance.PlanTags(h.cfg, res.ExistingTags, ev.AccountID, ev.Caller)
		if err != nil {
			h.logger.Warn("cannot plan tags", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "region", ev.Region, "resource", res.ID, "kind", res.Kind, "error", err)
			return err
		}
		for _, c := range conflicts {
			h.logger.Warn("tag conflict: preserving existing value", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "region", ev.Region, "resource", res.ID, "kind", res.Kind, "key", c.Key, "existing", c.Existing, "desired", c.Desired)
		}
		if len(toApply) == 0 {
			h.logger.Info("resource already compliant", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "region", ev.Region, "resource", res.ID, "kind", res.Kind, "dry_run", h.cfg.DryRun, "conflicts", len(conflicts))
			continue
		}
		if h.cfg.DryRun {
			h.logger.Info("dry-run: would apply tags", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "region", ev.Region, "resource", res.ID, "kind", res.Kind, "dry_run", true, "tags", toApply)
			continue
		}
		req := tagging.Request{
			AccountID: ev.AccountID, Region: ev.Region, Kind: res.Kind,
			ResourceID: res.ID, Tags: toApply, RoleARN: roleARN,
		}
		if err := h.tagWithRetry(ctx, req); err != nil {
			h.logger.Warn("tagging failed", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "region", ev.Region, "resource", res.ID, "kind", res.Kind, "error", err)
			return err
		}
		h.logger.Info("tags applied", "message_id", msg.MessageID, "event_id", ev.EventID, "account", ev.AccountID, "region", ev.Region, "resource", res.ID, "kind", res.Kind, "dry_run", false, "tags", toApply)
	}
	return nil
}

func (h *Handler) tagWithRetry(ctx context.Context, req tagging.Request) error {
	var lastErr error
	for attempt := 1; attempt <= h.cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = h.tagger.TagResources(ctx, req)
		if lastErr == nil {
			return nil
		}
		if !tagging.IsRetryable(lastErr) {
			return lastErr
		}
		if attempt == h.cfg.MaxAttempts {
			break
		}
		backoff := h.cfg.BaseBackoff * time.Duration(1<<(attempt-1))
		// Small jitter to avoid synchronised retries across a batch.
		h.mu.Lock()
		jitter := h.rand.Float64() * 0.1 * float64(backoff)
		h.mu.Unlock()
		if err := h.sleep(ctx, backoff+time.Duration(jitter)); err != nil {
			return err
		}
	}
	return fmt.Errorf("tagging %s %s after %d attempts: %w", req.Kind, req.ResourceID, h.cfg.MaxAttempts, lastErr)
}

// Package pipeline orchestrates tag compliance enforcement: it consumes
// SQS messages carrying EventBridge/CloudTrail events, evaluates them
// against the tag policy, and applies (or plans, in dry-run) tag writes
// through EC2/RDS APIs, with bounded concurrency, cancellation, retries
// and partial batch failure reporting.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/policy"
)

// Defaults.
const (
	DefaultMaxConcurrency = 5
	DefaultBaseBackoff    = 200 * time.Millisecond
	DefaultMaxBackoff     = 5 * time.Second

	// dedupeTTL bounds the in-memory duplicate-delivery window. Redelivery
	// of the same message within this window is a no-op success.
	dedupeTTL = 10 * time.Minute

	// maxWriteAttempts bounds in-process retries for throttled tag writes
	// (1 initial attempt + up to 3 retries).
	maxWriteAttempts = 4
)

// Options tunes the handler.
type Options struct {
	// MaxConcurrency caps in-flight resource processing (default 5).
	MaxConcurrency int
	// BaseBackoff and MaxBackoff bound exponential retry backoff for
	// throttling errors.
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
	// Sleep is injectable for tests; defaults to a ctx-aware sleep.
	Sleep func(ctx context.Context, d time.Duration) error
}

func (o *Options) applyDefaults() {
	if o.MaxConcurrency <= 0 {
		o.MaxConcurrency = DefaultMaxConcurrency
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = DefaultBaseBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = sleepCtx
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ItemResult is the per-message outcome reported to SQS. A result with
// Success=false becomes an SQS BatchItemFailure; retryable failures are
// re-delivered by SQS, permanent failures exhaust maxReceiveCount and
// land on the DLQ.
type ItemResult struct {
	MessageID  string
	Success    bool
	Retryable  bool
	Err        error
	Skipped    bool
	SkipReason string
	Resources  []ResourceOutcome
}

// ResourceOutcome describes the fate of one resource in a message.
type ResourceOutcome struct {
	ResourceID string
	Type       events.ResourceType
	Action     string // "tagged", "planned", "skipped", "no-change", "error"
	Detail     string
}

// SQSMessage is the minimal message surface the pipeline needs. The Lambda
// entrypoint adapts aws lambda sqs.Message into this.
type SQSMessage struct {
	MessageID     string
	ReceiptHandle string
	Body          string
	Attributes    map[string]string
}

// ClientProvider supplies per-account EC2/RDS API clients. The production
// implementation assumes the allowlisted cross-account role for member
// accounts and caches credentials; tests inject fakes.
type ClientProvider interface {
	// EC2 returns an EC2 client scoped to the given account. roleARN may
	// be empty for the pipeline's home account.
	EC2(ctx context.Context, accountID, roleARN string) (awsapi.EC2API, error)
	// RDS returns an RDS client scoped to the given account.
	RDS(ctx context.Context, accountID, roleARN string) (awsapi.RDSAPI, error)
}

// Handler processes SQS batches.
type Handler struct {
	evaluator *policy.Evaluator
	clients   ClientProvider
	log       *slog.Logger
	opts      Options

	mu   sync.Mutex
	seen map[string]time.Time // messageID -> first-seen time (dedupe window)
}

// New builds a Handler.
func New(ev *policy.Evaluator, provider ClientProvider, logger *slog.Logger, opts Options) *Handler {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(discardWriter{}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	opts.applyDefaults()
	return &Handler{
		evaluator: ev,
		clients:   provider,
		log:       logger,
		opts:      opts,
		seen:      make(map[string]time.Time),
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// ProcessBatch handles one SQS batch. Messages are processed concurrently
// with at most Options.MaxConcurrency (default 5) in flight. When ctx is
// cancelled, unfinished messages are reported as retryable failures so SQS
// redelivers them; no work is lost.
func (h *Handler) ProcessBatch(ctx context.Context, batch []SQSMessage) []ItemResult {
	h.expireDedupe()

	results := make([]ItemResult, 0, len(batch))
	var mu sync.Mutex
	sem := make(chan struct{}, h.opts.MaxConcurrency)
	var wg sync.WaitGroup

	for _, msg := range batch {
		if ctx.Err() != nil {
			// Cancellation: report the remainder as retryable failures.
			mu.Lock()
			results = append(results, ItemResult{
				MessageID: msg.MessageID,
				Err:       ctx.Err(),
				Retryable: true,
			})
			mu.Unlock()
			continue
		}

		wg.Add(1)
		go func(msg SQSMessage) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				results = append(results, ItemResult{
					MessageID: msg.MessageID,
					Err:       ctx.Err(),
					Retryable: true,
				})
				mu.Unlock()
				return
			}
			res := h.processMessage(ctx, msg)
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}(msg)
	}
	wg.Wait()
	return results
}

func (h *Handler) processMessage(ctx context.Context, msg SQSMessage) ItemResult {
	id := msg.MessageID
	log := h.log.With("message_id", id)

	// Duplicate delivery within the dedupe window: succeed without work.
	// Tag writes are idempotent anyway (we only create missing keys), so
	// this is an optimization plus log-noise control.
	if h.isDuplicate(id) {
		log.Info("duplicate delivery suppressed")
		return ItemResult{MessageID: id, Success: true, Skipped: true, SkipReason: "duplicate"}
	}
	h.markSeen(id)

	ev, err := events.Parse([]byte(msg.Body))
	if err != nil {
		if errors.Is(err, events.ErrUnsupported) {
			// Not our problem: succeed so the message is deleted instead of
			// burning redelivery attempts. Event pattern filtering should
			// prevent these from arriving at all.
			log.Info("unsupported event, ignoring", "error", err)
			return ItemResult{MessageID: id, Success: true, Skipped: true, SkipReason: "unsupported_event"}
		}
		// Malformed: permanent failure. Retrying cannot fix a bad body;
		// let it exhaust redelivery and land on the DLQ for review.
		log.Error("malformed event", "error", err)
		return ItemResult{MessageID: id, Err: fmt.Errorf("malformed message: %w", err), Retryable: false}
	}

	log = log.With("event_name", ev.EventName, "account", ev.AccountID,
		"region", ev.Region, "event_id", ev.ID)
	log.Info("processing event", "resources", len(ev.Resources))

	var outcomes []ResourceOutcome
	var firstErr error
	var firstRetryable bool

	for _, res := range ev.Resources {
		outcome, err := h.processResource(ctx, log, res)
		if outcome != nil {
			outcomes = append(outcomes, *outcome)
		}
		if err != nil && firstErr == nil {
			firstErr = err
			firstRetryable = errors.Is(err, awsapi.ErrThrottling) ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded)
			if errors.Is(err, awsapi.ErrResourceNotFound) {
				firstRetryable = false // permanent: the resource is gone
			}
		}
	}

	if firstErr != nil {
		return ItemResult{MessageID: id, Err: firstErr, Retryable: firstRetryable, Resources: outcomes}
	}
	return ItemResult{MessageID: id, Success: true, Resources: outcomes}
}

func (h *Handler) processResource(ctx context.Context, log *slog.Logger, res events.Resource) (*ResourceOutcome, error) {
	rlog := log.With("resource", res.ID, "type", string(res.Type),
		"account", res.AccountID, "region", res.Region)

	// Resolve the cross-account role FIRST, enforcing the allowlist before
	// any AWS call is made for this resource.
	roleARN, roleErr := h.evaluator.ResolveRole(res.AccountID)
	if roleErr != nil {
		rlog.Warn("cross-account role not allowlisted; skipping", "error", roleErr)
		return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "skipped", Detail: "role_not_allowlisted"}, roleErr
	}

	// Fetch current tags so we can preserve them and detect conflicts.
	existing, err := h.fetchExistingTags(ctx, res, roleARN)
	if err != nil {
		rlog.Error("describe tags failed", "error", err)
		return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "error", Detail: err.Error()}, err
	}

	evaluated := h.evaluator.Evaluate(res, existing)
	if evaluated.SkipReason != "" {
		rlog.Info("resource skipped", "reason", evaluated.SkipReason)
		for _, v := range evaluated.Violations {
			rlog.Warn("policy violation", "code", v.Code, "message", v.Message)
		}
		return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "skipped", Detail: evaluated.SkipReason}, nil
	}
	for _, v := range evaluated.Violations {
		rlog.Warn("policy violation", "code", v.Code, "message", v.Message)
	}

	// Collect keys to create. Conflicts and already-correct tags are
	// preserved and never overwritten.
	var toCreate []awsapi.Tag
	var planned, conflicted []string
	for _, a := range evaluated.Plan.Actions {
		switch a.Kind {
		case policy.ActionCreate:
			toCreate = append(toCreate, awsapi.Tag{Key: a.Key, Value: a.Value})
			planned = append(planned, a.Key+"="+a.Value)
		case policy.ActionConflict:
			conflicted = append(conflicted, fmt.Sprintf("%s(existing=%s, desired=%s)", a.Key, a.Existing, a.Value))
		}
	}

	if len(conflicted) > 0 {
		rlog.Warn("tag conflicts preserved", "conflicts", conflicted)
	}

	if len(toCreate) == 0 {
		rlog.Info("no tag changes needed")
		return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "no-change"}, nil
	}

	if h.evaluator.IsDryRun() {
		rlog.Info("dry-run: planned tags", "tags", planned)
		return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "planned", Detail: fmt.Sprintf("%v", planned)}, nil
	}

	if err := h.applyTags(ctx, res, roleARN, toCreate); err != nil {
		rlog.Error("tag write failed", "error", err)
		return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "error", Detail: err.Error()}, err
	}
	rlog.Info("tags applied", "tags", planned)
	return &ResourceOutcome{ResourceID: res.ID, Type: res.Type, Action: "tagged", Detail: fmt.Sprintf("%v", planned)}, nil
}

func (h *Handler) fetchExistingTags(ctx context.Context, res events.Resource, roleARN string) ([]events.Tag, error) {
	switch res.Type {
	case events.ResourceInstance, events.ResourceVolume:
		ec2cli, err := h.clients.EC2(ctx, res.AccountID, roleARN)
		if err != nil {
			return nil, err
		}
		_, perResource, err := ec2cli.DescribeTags(ctx, []string{res.ID})
		if err != nil {
			return nil, err
		}
		sdkTags := perResource[res.ID]
		out := make([]events.Tag, 0, len(sdkTags))
		for _, t := range sdkTags {
			out = append(out, events.Tag{Key: t.Key, Value: t.Value})
		}
		return out, nil
	case events.ResourceDBInstance:
		rdscli, err := h.clients.RDS(ctx, res.AccountID, roleARN)
		if err != nil {
			return nil, err
		}
		sdkTags, err := rdscli.ListTags(ctx, res.ID)
		if err != nil {
			return nil, err
		}
		out := make([]events.Tag, 0, len(sdkTags))
		for _, t := range sdkTags {
			out = append(out, events.Tag{Key: t.Key, Value: t.Value})
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown resource type %q", res.Type)
	}
}

func (h *Handler) applyTags(ctx context.Context, res events.Resource, roleARN string, tags []awsapi.Tag) error {
	return withRetries(ctx, h.opts, func() error {
		switch res.Type {
		case events.ResourceInstance, events.ResourceVolume:
			ec2cli, err := h.clients.EC2(ctx, res.AccountID, roleARN)
			if err != nil {
				return err
			}
			return ec2cli.CreateTags(ctx, []string{res.ID}, tags)
		case events.ResourceDBInstance:
			rdscli, err := h.clients.RDS(ctx, res.AccountID, roleARN)
			if err != nil {
				return err
			}
			return rdscli.AddTags(ctx, res.ID, tags)
		default:
			return fmt.Errorf("unknown resource type %q", res.Type)
		}
	})
}

// withRetries retries throttling errors with exponential backoff and jitter,
// respecting context cancellation between attempts. Permanent errors (not
// found, access denied, malformed) return immediately so the message fails
// the batch item instead of burning attempts.
func withRetries(ctx context.Context, opts Options, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < maxWriteAttempts; attempt++ {
		if attempt > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			delay := opts.BaseBackoff * (1 << uint(attempt-1))
			if delay > opts.MaxBackoff {
				delay = opts.MaxBackoff
			}
			// Jitter: uniform in [0.5*delay, 1.25*delay].
			jitter := time.Duration(float64(delay) * (0.5 + 0.75*rand.Float64()))
			if err := opts.Sleep(ctx, jitter); err != nil {
				return err
			}
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if !errors.Is(err, awsapi.ErrThrottling) {
			return err
		}
	}
	return lastErr
}

// ---------------------------------------------------------------------------
// Dedupe
// ---------------------------------------------------------------------------

func (h *Handler) isDuplicate(messageID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, dup := h.seen[messageID]
	return dup
}

func (h *Handler) markSeen(messageID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen[messageID] = h.opts.Now()
}

func (h *Handler) expireDedupe() {
	cutoff := h.opts.Now().Add(-dedupeTTL)
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, t := range h.seen {
		if t.Before(cutoff) {
			delete(h.seen, id)
		}
	}
}

// Package pipeline orchestrates tag compliance for a batch of SQS messages.
// It is transport-agnostic: the Lambda handler feeds it decoded EventBridge
// event bodies, and it returns per-message outcomes so the handler can map
// failures onto SQS partial batch responses.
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

	"github.com/example/tag-compliance-pipeline/internal/awsclient"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/policy"
)

// Outcome classifies the result of processing one message.
type Outcome int

const (
	// OutcomeOK: processed successfully (applied, no-op, or dry-run plan).
	OutcomeOK Outcome = iota
	// OutcomeSkip: intentionally not processed (ASG-managed, unsupported event,
	// duplicate). Treated as success for the batch.
	OutcomeSkip
	// OutcomeRetry: transient failure (throttling, IAM propagation, network).
	// The message must be returned to the queue for redrive.
	OutcomeRetry
	// OutcomeFail: permanent failure (malformed message, unmapped account).
	// Returned to the queue so the redrive policy eventually lands it on the DLQ.
	OutcomeFail
)

func (o Outcome) String() string {
	switch o {
	case OutcomeOK:
		return "ok"
	case OutcomeSkip:
		return "skip"
	case OutcomeRetry:
		return "retry"
	default:
		return "fail"
	}
}

// Result is the per-message result reported to the caller.
type Result struct {
	MessageID string
	EventID   string
	Outcome   Outcome
	Reason    string
	Detail    map[string]any
}

// Deduper tracks in-flight event IDs to drop duplicate deliveries. It is safe
// for concurrent use. Entries expire after a TTL so late redeliveries of a
// still-open incident are not swallowed forever.
type Deduper struct {
	ttl  time.Duration
	mu   sync.Mutex
	seen map[string]time.Time
	now  func() time.Time
}

// NewDeduper returns a Deduper with the given TTL.
func NewDeduper(ttl time.Duration) *Deduper {
	return &Deduper{ttl: ttl, seen: map[string]time.Time{}, now: time.Now}
}

// Seen reports whether the event ID was already processed, recording it if not.
func (d *Deduper) Seen(eventID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	for id, t := range d.seen {
		if now.Sub(t) > d.ttl {
			delete(d.seen, id)
		}
	}
	if _, dup := d.seen[eventID]; dup {
		return true
	}
	d.seen[eventID] = now
	return false
}

// Processor applies tag policy to create events.
type Processor struct {
	cfg     config.Config
	log     *slog.Logger
	writer  awsclient.TagWriter
	assumer awsclient.RoleAssumer
	dedup   *Deduper

	// concurrency caps in-flight resource operations (hard cap 5).
	sem chan struct{}
}

// Options configures a Processor.
type Options struct {
	Logger   *slog.Logger
	Writer   awsclient.TagWriter
	Assumer  awsclient.RoleAssumer
	DedupTTL time.Duration
}

// New builds a Processor. Writer and Assumer may be nil in dry-run mode where
// no AWS calls are made; otherwise they are required.
func New(cfg config.Config, opts Options) (*Processor, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(nopHandler{})
	}
	if !cfg.DryRun && (opts.Writer == nil || opts.Assumer == nil) {
		return nil, errors.New("non-dry-run mode requires a TagWriter and RoleAssumer")
	}
	ttl := opts.DedupTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	n := cfg.MaxConcurrency
	if n > config.MaxConcurrencyCap {
		n = config.MaxConcurrencyCap
	}
	return &Processor{
		cfg:     cfg,
		log:     log,
		writer:  opts.Writer,
		assumer: opts.Assumer,
		dedup:   NewDeduper(ttl),
		sem:     make(chan struct{}, n),
	}, nil
}

type nopHandler struct{}

func (nopHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (nopHandler) Handle(context.Context, slog.Record) error { return nil }
func (nopHandler) WithAttrs([]slog.Attr) slog.Handler        { return nopHandler{} }
func (nopHandler) WithGroup(string) slog.Handler             { return nopHandler{} }

// Process handles one raw SQS message body (an EventBridge event JSON).
// It never panics on bad input; malformed messages yield OutcomeFail.
func (p *Processor) Process(ctx context.Context, messageID string, body []byte) Result {
	res := Result{MessageID: messageID, Outcome: OutcomeFail, Reason: "unprocessed"}

	ev, err := events.Parse(body)
	if err != nil {
		if errors.Is(err, events.ErrMalformed) {
			res.Reason = "malformed"
			p.log.Warn("malformed event, will not retry",
				"message_id", messageID, "error", err.Error())
			return res
		}
		res.Reason = "parse-error"
		p.log.Error("event parse error", "message_id", messageID, "error", err.Error())
		return res
	}
	res.EventID = ev.EventID
	res.Detail = map[string]any{
		"event_name": ev.EventName,
		"account":    ev.AccountID,
		"region":     ev.Region,
		"caller":     ev.DerivedCaller(),
	}

	if p.dedup.Seen(ev.EventID) {
		res.Outcome = OutcomeSkip
		res.Reason = "duplicate"
		p.log.Info("duplicate event delivery suppressed",
			"message_id", messageID, "event_id", ev.EventID)
		return res
	}

	if len(ev.Resources) == 0 {
		res.Outcome = OutcomeSkip
		res.Reason = "unsupported-event"
		p.log.Info("event not managed by this pipeline",
			"message_id", messageID, "event_id", ev.EventID, "event_name", ev.EventName)
		return res
	}

	if err := p.processEvent(ctx, ev, &res); err != nil {
		var rt *RetryableError
		if errors.As(err, &rt) {
			res.Outcome = OutcomeRetry
			res.Reason = "retryable"
		} else {
			res.Outcome = OutcomeFail
			res.Reason = "permanent"
		}
		res.Detail["error"] = err.Error()
		p.log.Error("event processing failed",
			"message_id", messageID, "event_id", ev.EventID,
			"outcome", res.Outcome.String(), "error", err.Error())
		return res
	}
	res.Outcome = OutcomeOK
	if res.Reason == "unprocessed" {
		res.Reason = "processed"
	}
	return res
}

// RetryableError marks transient failures worth redriving.
type RetryableError struct{ Err error }

func (e *RetryableError) Error() string { return e.Err.Error() }
func (e *RetryableError) Unwrap() error { return e.Err }

func (p *Processor) processEvent(ctx context.Context, ev *events.CreateEvent, res *Result) error {
	if _, ok := p.cfg.Environment(ev.AccountID); !ok {
		// Fail closed: unknown account cannot be classified, but redriving will
		// not fix a missing mapping, so this is permanent.
		return fmt.Errorf("account %s has no environment mapping", ev.AccountID)
	}

	// Cross-account roles must be allowlisted; never assume anything else.
	role, ok := p.cfg.Roles[ev.AccountID]
	if !ok {
		return fmt.Errorf("account %s has no allowlisted role", ev.AccountID)
	}
	if !p.cfg.DryRun {
		roleARN := fmt.Sprintf("arn:aws:iam::%s:role/%s", ev.AccountID, role.RoleName)
		session := "tag-compliance-" + sanitize(ev.EventID)
		err := p.withRetry(ctx, func(ctx context.Context) error {
			_, aerr := p.assumer.AssumeRole(ctx, roleARN, session, role.ExternalID)
			return aerr
		})
		if err != nil {
			// Role trust propagation lag right after org changes is transient.
			return classifyErr(err)
		}
		p.log.Debug("assumed cross-account role", "role_arn", roleARN, "event_id", ev.EventID)
	}

	for _, r := range ev.Resources {
		if err := p.processResource(ctx, ev, r, res); err != nil {
			return err
		}
	}
	return nil
}

// withRetry runs fn with the configured retry budget, backing off only on
// retryable (throttling/timeout) errors and honouring ctx cancellation.
func (p *Processor) withRetry(ctx context.Context, fn func(context.Context) error) error {
	var err error
	for attempt := 1; attempt <= p.cfg.RetryAttempts; attempt++ {
		err = fn(ctx)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !errors.Is(err, awsclient.ErrThrottled) {
			return err // only throttling is retried in-function
		}
		if attempt < p.cfg.RetryAttempts {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(awsclient.RetryBackoff(attempt)):
			}
		}
	}
	return err
}

func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return "session"
	}
	return string(out)
}

func (p *Processor) processResource(ctx context.Context, ev *events.CreateEvent, r events.Resource, res *Result) error {
	log := p.log.With(
		"event_id", ev.EventID,
		"resource_kind", r.Kind,
		"resource_id", r.ID,
		"dry_run", p.cfg.DryRun,
	)

	// Bound concurrency across resources within and across batches.
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return &RetryableError{Err: fmt.Errorf("context cancelled: %w", ctx.Err())}
	}

	if r.ID == "" {
		// Resource not yet visible (e.g. ID not echoed back): retry later.
		return &RetryableError{Err: fmt.Errorf("resource id not yet available for %s", r.Kind)}
	}

	var existing map[string]string
	var err error
	if p.cfg.DryRun {
		// In dry-run we still evaluate policy, but treat existing tags as unknown
		// (only request-time tags are visible) and never call AWS.
		existing = map[string]string{}
		for k, v := range r.ExtraTags {
			existing[k] = v
		}
	} else {
		err = p.withRetry(ctx, func(ctx context.Context) error {
			var derr error
			existing, derr = p.writer.DescribeExistingTags(ctx, r.Kind, ev.Region, r.ID)
			return derr
		})
		if err != nil {
			if errors.Is(err, awsclient.ErrResourceNotFound) {
				log.Warn("resource no longer exists, skipping", "error", err.Error())
				res.Reason = "resource-gone"
				return nil // permanent skip: tagging a deleted resource is pointless
			}
			return classifyErr(err)
		}

		managed, err := p.writer.IsASGManaged(ctx, r.Kind, ev.Region, r.ID)
		if err != nil {
			return classifyErr(err)
		}
		if managed {
			log.Info("skipping Auto Scaling managed instance")
			res.Reason = "asg-managed"
			return nil
		}
	}

	decision, err := policy.Evaluate(p.cfg, ev, existing)
	if err != nil {
		return err // permanent: config/policy problem
	}

	if len(decision.Conflicts) > 0 {
		for _, c := range decision.Conflicts {
			log.Warn("tag conflict, not overwriting",
				"tag_key", c.Key, "existing_value", c.Existing, "required_value", c.Wanted)
		}
		res.Detail["conflicts"] = decision.Conflicts
	}

	if len(decision.Apply) == 0 {
		log.Info("no tag changes needed", "reason", decision.Reason)
		if res.Reason == "unprocessed" {
			res.Reason = decision.Reason
		}
		return nil
	}

	if p.cfg.DryRun {
		log.Info("dry-run: would apply tags", "tags", decision.Apply)
		if res.Reason == "unprocessed" {
			res.Reason = "dry-run-plan"
		}
		return nil
	}

	var applied []string
	err = p.withRetry(ctx, func(ctx context.Context) error {
		var aerr error
		applied, aerr = p.writer.EnsureTags(ctx, r.Kind, ev.Region, r.ID, decision.Apply)
		return aerr
	})
	if err != nil {
		return classifyErr(err)
	}
	log.Info("applied tags", "tags", applied, "conflicts", len(decision.Conflicts))
	if res.Reason == "unprocessed" {
		res.Reason = "tags-applied"
	}
	return nil
}

// classifyErr maps writer errors onto retry semantics.
func classifyErr(err error) error {
	if errors.Is(err, awsclient.ErrThrottled) {
		return &RetryableError{Err: err}
	}
	if errors.Is(err, awsclient.ErrResourceNotFound) {
		return err // permanent: resource gone
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "expiredtoken") ||
		strings.Contains(lower, "conflict") && strings.Contains(lower, "credential") {
		// IAM/credential propagation lag right after role creation: retryable.
		return &RetryableError{Err: err}
	}
	return err
}

// ProcessBatch runs Process over many messages concurrently (bounded by the
// processor semaphore) and collects results in input order. It honours context
// cancellation: in-flight work drains, remaining messages are marked retryable.
func (p *Processor) ProcessBatch(ctx context.Context, bodies [][]byte, ids []string) []Result {
	results := make([]Result, len(bodies))
	var wg sync.WaitGroup
	var mu sync.Mutex
	next := 0

	worker := func() {
		defer wg.Done()
		for {
			mu.Lock()
			if next >= len(bodies) {
				mu.Unlock()
				return
			}
			i := next
			next++
			mu.Unlock()

			if ctx.Err() != nil {
				results[i] = Result{
					MessageID: ids[i],
					Outcome:   OutcomeRetry,
					Reason:    "cancelled",
					Detail:    map[string]any{"error": ctx.Err().Error()},
				}
				continue
			}
			results[i] = p.Process(ctx, ids[i], bodies[i])
		}
	}

	n := p.cfg.MaxConcurrency
	if n > len(bodies) {
		n = len(bodies)
	}
	if n < 1 {
		n = 1
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go worker()
	}
	wg.Wait()
	return results
}

// MarshalResult is a helper for tests/logging: JSON-encode a Result.
func MarshalResult(r Result) string {
	b, _ := json.Marshal(r)
	return string(b)
}

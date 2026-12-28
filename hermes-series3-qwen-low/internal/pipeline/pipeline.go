// Package pipeline implements the tag compliance processor: it turns parsed
// CloudTrail events into tag enforcement decisions, with dry-run support,
// bounded concurrency, deduplication, conflict reporting, and ASG skipping.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/errs"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/policy"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// Outcome describes what happened to one event.
type Outcome string

const (
	// OutcomeTagged: all required tags applied (or already present).
	OutcomeTagged Outcome = "tagged"
	// OutcomePlanned: dry-run; tags would be applied, nothing written.
	OutcomePlanned Outcome = "planned"
	// OutcomeSkipped: event not ours, ASG-managed, or otherwise skipped.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeDuplicate: event ID already processed in this process lifetime.
	OutcomeDuplicate Outcome = "duplicate"
	// OutcomeFailed: processing failed; error carries retry disposition.
	OutcomeFailed Outcome = "failed"
)

// Result is the per-event report emitted to structured logs.
type Result struct {
	EventID    string     `json:"event_id"`
	Account    string     `json:"account"`
	Region     string     `json:"region"`
	EventName  string     `json:"event_name"`
	CreatedBy  string     `json:"created_by"`
	Outcome    Outcome    `json:"outcome"`
	Resources  []string   `json:"resources,omitempty"`
	Conflicts  []Conflict `json:"conflicts,omitempty"`
	Err        string     `json:"error,omitempty"`
	Retryable  bool       `json:"retryable,omitempty"`
	DryRun     bool       `json:"dry_run"`
	DurationMS int64      `json:"duration_ms"`
}

// Conflict records an existing tag that disagrees with the policy value.
type Conflict struct {
	Resource string `json:"resource"`
	Key      string `json:"key"`
	Existing string `json:"existing"`
	Desired  string `json:"desired"`
}

// Processor enforces the tag policy on parsed events.
type Processor struct {
	cfg     *policy.Config
	factory tagger.Factory
	logger  *slog.Logger
	dryRun  bool

	mu     sync.Mutex
	seen   map[string]seenEntry // processed event IDs (in-process dedupe)
	sem    chan struct{}        // bounds in-flight resource tagging
	wg     sync.WaitGroup
	ttlDur time.Duration // dedupe entry TTL
}

// seenEntry timestamps a dedupe record so stale entries can be pruned.
type seenEntry struct{ at time.Time }

// NewProcessor builds a processor. maxConcurrency bounds simultaneous
// resource-tagging operations across all events in flight (default 5).
func NewProcessor(cfg *policy.Config, factory tagger.Factory, logger *slog.Logger, dryRun bool, maxConcurrency int) *Processor {
	if maxConcurrency <= 0 {
		maxConcurrency = 5
	}
	return &Processor{
		cfg:     cfg,
		factory: factory,
		logger:  logger,
		dryRun:  dryRun,
		seen:    make(map[string]seenEntry),
		sem:     make(chan struct{}, maxConcurrency),
		ttlDur:  time.Hour,
	}
}

// Process handles one raw SQS message body (an EventBridge envelope).
//
// Return value semantics for the SQS handler:
//   - (result, nil): message is acked (delete from queue), including skips,
//     duplicates, and permanent failures (malformed, policy, not-found).
//   - (result, err): message is returned as a batch item failure for
//     redelivery when errs.Classify(err) == Retryable.
//
// Cancellation: if ctx is canceled, Process returns ctx.Err() and stops
// spawning work; the SQS handler then fails the whole batch so messages are
// redelivered on the next invocation.
func (p *Processor) Process(ctx context.Context, raw []byte) (Result, error) {
	start := time.Now()

	evt, err := events.Parse(raw)
	if err != nil {
		var malformed *errs.MalformedError
		if !errors.As(err, &malformed) {
			return Result{}, err
		}
		// Malformed message: log and drop (never retryable).
		p.logger.Error("malformed message dropped", "error", err.Error())
		return Result{Outcome: OutcomeSkipped, Err: "malformed", DryRun: p.dryRun}, nil
	}
	if evt == nil {
		// Not our event type / not a CloudTrail API call: ack.
		return Result{Outcome: OutcomeSkipped, Err: "not a governed event", DryRun: p.dryRun}, nil
	}

	res := Result{
		EventID:   evt.EventID,
		Account:   evt.Account,
		Region:    evt.Region,
		EventName: evt.EventName,
		CreatedBy: evt.CreatedBy,
		DryRun:    p.dryRun,
	}

	// In-process dedupe: EventBridge/SQS can deliver the same event more than
	// once (at-least-once). Tag writes are idempotent, but reprocessing wastes
	// API calls and pollutes logs; we ack duplicates.
	p.mu.Lock()
	if _, dup := p.seen[evt.EventID]; dup {
		p.mu.Unlock()
		p.logger.Info("duplicate event acked", "event_id", evt.EventID)
		res.Outcome = OutcomeDuplicate
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}
	p.seen[evt.EventID] = seenEntry{at: time.Now()}
	p.mu.Unlock()

	// Policy: resolve environment from the account mapping.
	env, err := p.cfg.EnvironmentForAccount(evt.Account)
	if err != nil {
		p.logger.Error("policy violation, dropping event", "event_id", evt.EventID, "account", evt.Account, "error", err.Error())
		res.Outcome = OutcomeSkipped
		res.Err = "policy: " + err.Error()
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}

	// ASG-managed instances are owned by the Auto Scaling group's own tag
	// propagation; tagging them would fight it.
	if evt.IsASGManaged() {
		p.logger.Info("skipping ASG-managed launch", "event_id", evt.EventID, "caller", evt.Caller.Type)
		res.Outcome = OutcomeSkipped
		res.Err = "asg-managed"
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}

	desired := p.cfg.DesiredTags(evt.Account, env, evt.CreatedBy)

	// Tag each resource, bounded concurrency, honoring cancellation.
	var (
		tagWg    sync.WaitGroup
		resMut   sync.Mutex
		failures []error
	)
	for _, r := range evt.Resources {
		if err := ctx.Err(); err != nil {
			p.releaseSeen(evt.EventID)
			return res, err // propagate cancellation to fail the batch
		}
		id := r.ID
		kind := r.Kind
		p.wg.Add(1)
		tagWg.Add(1)
		go func() {
			defer tagWg.Done()
			defer p.wg.Done()
			// Cancellation-aware concurrency bound: if the invocation context
			// is canceled while waiting for a slot, abandon this resource.
			select {
			case p.sem <- struct{}{}:
				defer func() { <-p.sem }()
			case <-ctx.Done():
				p.logger.Warn("canceled while awaiting tagging slot", "resource", string(kind)+":"+id)
				resMut.Lock()
				failures = append(failures, ctx.Err())
				resMut.Unlock()
				return
			}
			outcome, conflict, err := p.processResource(ctx, evt, env, kind, id, desired)
			resMut.Lock()
			defer resMut.Unlock()
			if conflict != nil {
				res.Conflicts = append(res.Conflicts, *conflict)
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("%s %s: %w", kind, id, err))
				return
			}
			res.Resources = append(res.Resources, string(kind)+":"+id+"="+outcome)
		}()
	}
	tagWg.Wait()

	if err := ctx.Err(); err != nil {
		p.releaseSeen(evt.EventID)
		return res, err
	}

	if len(failures) > 0 {
		// Partial failure: report all, retry only if any failure is retryable.
		combined := errors.Join(failures...)
		retryable := errs.Classify(combined) == errs.Retryable
		res.Outcome = OutcomeFailed
		res.Err = combined.Error()
		res.Retryable = retryable
		res.DurationMS = time.Since(start).Milliseconds()
		p.logger.Error("event processing failed",
			"event_id", evt.EventID, "error", combined.Error(), "retryable", retryable)
		if retryable {
			// Release the dedupe claim so redelivery reprocesses instead of
			// being acked as a duplicate.
			p.releaseSeen(evt.EventID)
			return res, combined
		}
		return res, nil // permanent partial failure: drop, do not redeliver
	}

	if p.dryRun {
		res.Outcome = OutcomePlanned
	} else {
		res.Outcome = OutcomeTagged
	}
	res.DurationMS = time.Since(start).Milliseconds()
	p.logger.Info("event processed",
		"event_id", evt.EventID, "outcome", string(res.Outcome),
		"account", evt.Account, "region", evt.Region,
		"environment", env, "created_by", evt.CreatedBy,
		"resources", len(evt.Resources), "conflicts", len(res.Conflicts),
		"dry_run", p.dryRun, "duration_ms", res.DurationMS)
	return res, nil
}

// processResource applies (or plans) required tags on one resource.
//
// Merge semantics:
//   - Existing tags are preserved; we only add missing required tags.
//   - If an existing required tag has a *different* value, that is a conflict:
//     we log and report it but never overwrite (overwriting could destroy
//     deliberate ownership tags set by other systems).
//   - Resources already carrying aws:autoscaling:groupName are skipped.
func (p *Processor) processResource(ctx context.Context, evt *events.ParsedEvent, env string, kind events.ResourceKind, id string, desired map[string]string) (string, *Conflict, error) {
	t, err := p.factory.Tagger(ctx, evt.Account, evt.Region)
	if err != nil {
		return "", nil, err
	}

	existing, err := t.GetTags(ctx, kind, id)
	if err != nil {
		var notFound *errs.NotFoundError
		if errors.As(err, &notFound) {
			// Resource vanished (e.g. volume deleted immediately after
			// creation). Nothing to tag; treat as skip, not failure.
			p.logger.Warn("resource not found, skipping", "resource", id, "error", err.Error())
			return "not-found-skip", nil, nil
		}
		return "", nil, err
	}

	// ASG check at write time: the authoritative signal is the tag itself.
	if existing[policy.ASGGroupTag] != "" {
		p.logger.Info("skipping ASG-managed resource (tag present)", "resource", id)
		return "asg-skip", nil, nil
	}

	var conflict *Conflict
	toAdd := make(map[string]string)
	for _, key := range policy.SortedKeys(desired) {
		want := desired[key]
		if have, ok := existing[key]; ok {
			if have == want {
				continue // already compliant, preserve
			}
			// Existing value differs: report conflict, preserve existing.
			c := Conflict{Resource: string(kind) + ":" + id, Key: key, Existing: have, Desired: want}
			p.logger.Warn("tag conflict, preserving existing value",
				"resource", c.Resource, "key", key, "existing", have, "desired", want)
			if conflict == nil {
				conflict = &c
			}
			continue
		}
		toAdd[key] = want
	}

	if p.dryRun {
		p.logger.Info("dry-run: would apply tags",
			"resource", string(kind)+":"+id, "tags", fmt.Sprint(toAdd),
			"environment", env)
		return "planned", conflict, nil
	}
	if len(toAdd) == 0 {
		return "already-compliant", conflict, nil
	}
	if err := t.AddTags(ctx, kind, id, toAdd); err != nil {
		return "", conflict, err
	}
	return "applied", conflict, nil
}

// releaseSeen drops a dedupe claim so a redelivered event reprocesses.
func (p *Processor) releaseSeen(eventID string) {
	p.mu.Lock()
	delete(p.seen, eventID)
	p.mu.Unlock()
}

// Wait blocks until all in-flight resource tagging completes. Used by tests
// and by the Lambda handler shutdown path to respect cancellation cleanly.
func (p *Processor) Wait() {
	p.wg.Wait()
}

// PruneDedupe drops dedupe entries older than the TTL. The SQS handler calls
// it periodically so long-lived warm containers do not grow memory forever.
func (p *Processor) PruneDedupe() {
	cutoff := time.Now().Add(-p.ttlDur)
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, ent := range p.seen {
		if ent.at.Before(cutoff) {
			delete(p.seen, id)
		}
	}
}

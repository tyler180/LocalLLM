// Package pipeline orchestrates tag enforcement: it consumes SQS batches of
// EventBridge/CloudTrail messages, enforces concurrency bounds and
// cancellation, deduplicates, classifies failures (permanent vs retryable),
// and reports partial batch failures for Lambda's ESM partial response mode.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"golang.org/x/sync/errgroup"

	"tagenforcer/internal/awsapi"
	"tagenforcer/internal/config"
	"tagenforcer/internal/events"
	"tagenforcer/internal/policy"
)

// Message is one SQS record as seen by the pipeline.
type Message struct {
	MessageID     string
	ReceiptHandle string
	Body          string
}

// Outcome classifies how a message was handled.
type Outcome string

const (
	OutcomeProcessed Outcome = "processed" // tags applied (or planned in dry-run)
	OutcomeSkipped   Outcome = "skipped"   // ASG-managed, duplicate, or no-op
	OutcomeDropped   Outcome = "dropped"   // permanent failure: do not retry
	OutcomeFailed    Outcome = "failed"    // transient failure: retry via SQS
)

// Result is the per-message outcome reported back to SQS.
type Result struct {
	MessageID string
	Outcome   Outcome
	Err       error
}

// Processor enforces tags on the resources described by one message.
type Processor struct {
	cfg     *config.Config
	clients awsapi.AccountTagClients
	logger  *slog.Logger
	dryRun  func() bool
	dedupe  *dedupeCache
	nowFunc func() int64
}

// New builds a Processor. clients and logger are injected for tests.
func New(cfg *config.Config, clients awsapi.AccountTagClients, logger *slog.Logger) *Processor {
	return &Processor{
		cfg:     cfg,
		clients: clients,
		logger:  logger,
		dryRun:  func() bool { return cfg.DryRun },
		dedupe:  newDedupeCache(cfg.DedupeTTLSeconds),
		nowFunc: nil,
	}
}

// ProcessBatch handles an SQS batch. It processes messages concurrently up to
// cfg.MaxConcurrency, respects context cancellation, and returns per-message
// results suitable for Lambda's partial batch item failures response.
//
// Failure semantics:
//   - Permanent failures (malformed JSON, unsupported event, unmapped account,
//     resource not found) are OutcomeDropped: Lambda reports them as
//     processed so they are deleted from the queue, and a structured
//     "policy_violation"/"permanent_failure" log is emitted for triage.
//   - Transient failures (AWS throttling, network, assume-role errors) are
//     OutcomeFailed: Lambda omits them from batchItemFailures-success so SQS
//     redelivers; after maxReceiveCount they land on the DLQ.
func (p *Processor) ProcessBatch(ctx context.Context, messages []Message) []Result {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(p.cfg.MaxConcurrency)

	results := make([]Result, len(messages))
	var mu sync.Mutex

	for i, msg := range messages {
		msg := msg
		i := i
		g.Go(func() error {
			res := p.processOne(ctx, msg)
			mu.Lock()
			results[i] = res
			mu.Unlock()
			// Never abort the group on a per-message failure: partial batch
			// handling means each message's fate is independent. Cancellation
			// is the only reason to stop early, and errgroup ctx handles that.
			return nil
		})
	}
	_ = g.Wait()

	// If the context was cancelled, mark unfinished messages as failed so
	// they get redelivered.
	for i, msg := range messages {
		if results[i].MessageID == "" {
			results[i] = Result{MessageID: msg.MessageID, Outcome: OutcomeFailed, Err: context.Canceled}
		}
	}
	return results
}

func (p *Processor) processOne(ctx context.Context, msg Message) Result {
	log := p.logger.With("message_id", msg.MessageID)

	// Cancellation: report as failed so SQS redelivers later.
	if err := ctx.Err(); err != nil {
		return Result{MessageID: msg.MessageID, Outcome: OutcomeFailed, Err: err}
	}

	// Deduplication: SQS delivers at-least-once; EventBridge may also redeliver
	// identical events. Skip bodies we have already processed recently.
	key := dedupeKey(msg.Body)
	if p.dedupe.seen(key, p.now()) {
		log.Info("duplicate message skipped")
		return Result{MessageID: msg.MessageID, Outcome: OutcomeSkipped}
	}

	parsed, err := events.Parse([]byte(msg.Body))
	if err != nil {
		if errors.Is(err, events.ErrMalformedEvent) {
			log.Error("permanent_failure", "error", err)
			return Result{MessageID: msg.MessageID, Outcome: OutcomeDropped, Err: err}
		}
		log.Error("failed_failure", "error", err)
		return Result{MessageID: msg.MessageID, Outcome: OutcomeFailed, Err: err}
	}

	ct := parsed.CloudTrail
	env := parsed.Envelope
	if ct.ErrorCode != "" {
		// The API call itself failed in CloudTrail; nothing was created.
		log.Info("api call failed upstream, nothing to tag", "errorCode", ct.ErrorCode)
		p.dedupe.mark(key, p.now())
		return Result{MessageID: msg.MessageID, Outcome: OutcomeSkipped}
	}

	resources, err := events.ExtractResources(ct)
	if err != nil {
		if errors.Is(err, events.ErrUnsupportedEvent) {
			log.Info("unsupported event skipped", "eventName", ct.EventName)
			p.dedupe.mark(key, p.now())
			return Result{MessageID: msg.MessageID, Outcome: OutcomeSkipped}
		}
		log.Error("permanent_failure", "error", err)
		return Result{MessageID: msg.MessageID, Outcome: OutcomeDropped, Err: err}
	}

	accountID := events.SourceAccount(ct, env)
	region := events.Region(env, ct)
	if accountID == "" {
		log.Error("permanent_failure", "error", "could not resolve source account")
		return Result{MessageID: msg.MessageID, Outcome: OutcomeDropped, Err: errors.New("no source account")}
	}

	createdBy := events.CreatedBy(ct)
	asgInRequest := events.RequestHasASGTag(ct)

	log = log.With("account", accountID, "region", region, "event", ct.EventName, "createdby", createdBy)

	allSkipped := true
	for _, res := range resources {
		skipped, err := p.enforce(ctx, log, res, accountID, region, createdBy, asgInRequest)
		if err != nil {
			if errors.Is(err, awsapi.ErrResourceNotFound) {
				log.Warn("resource_missing_skipped", "resource", res.ID)
				continue // permanent for this resource; other resources may succeed
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return Result{MessageID: msg.MessageID, Outcome: OutcomeFailed, Err: err}
			}
			// Unmapped account or AWS error: transient (mapping may be fixed,
			// AWS may recover) -> retryable.
			log.Error("retryable_failure", "resource", res.ID, "error", err)
			p.dedupe.release(key)
			return Result{MessageID: msg.MessageID, Outcome: OutcomeFailed, Err: err}
		}
		if !skipped {
			allSkipped = false
		}
	}

	p.dedupe.mark(key, p.now())
	if allSkipped {
		return Result{MessageID: msg.MessageID, Outcome: OutcomeSkipped}
	}
	return Result{MessageID: msg.MessageID, Outcome: OutcomeProcessed}
}

// enforce returns whether the resource was skipped (ASG-managed or already
// compliant) and any error.
func (p *Processor) enforce(ctx context.Context, log *slog.Logger, res events.Resource, accountID, region, createdBy string, asgInRequest bool) (bool, error) {
	client, err := p.clients.For(accountID, region)
	if err != nil {
		return false, fmt.Errorf("resolve client for %s/%s: %w", accountID, region, err)
	}

	existing, exists, err := client.DescribeTags(ctx, res.ID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("%w: %s", awsapi.ErrResourceNotFound, res.ID)
	}

	asgManaged := asgInRequest
	if _, ok := existing[events.ASGTagKey]; ok {
		asgManaged = true
	}

	plan, err := policy.Evaluate(policy.Input{
		ResourceID:       res.ID,
		Kind:             res.Kind,
		AccountID:        accountID,
		Region:           region,
		CreatedBy:        createdBy,
		EnvironmentBy:    p.cfg.EnvironmentByAccount,
		ExistingTags:     existing,
		ASGManaged:       asgManaged,
		ManagedByDefault: p.cfg.ManagedByDefault,
	})
	if err != nil {
		return false, err // e.g. unmapped account: retryable until mapping is fixed
	}

	for _, c := range plan.Conflicts {
		log.Warn("tag_conflict", "resource", c.ResourceID, "key", c.Key, "existing", c.Existing, "reason", c.Reason)
	}

	if plan.Skipped {
		log.Info("resource_skipped", "resource", res.ID, "reason", plan.SkipReason)
		return true, nil
	}

	if len(plan.TagsToAdd) == 0 {
		log.Info("already_compliant", "resource", res.ID)
		return true, nil
	}

	tagMap := map[string]string{}
	for _, t := range plan.TagsToAdd {
		tagMap[t.Key] = t.Value
	}

	if p.dryRun() {
		b, _ := json.Marshal(tagMap)
		log.Info("dry_run_plan", "resource", res.ID, "tags", string(b))
		return false, nil
	}

	if err := client.ApplyTags(ctx, res.ID, tagMap); err != nil {
		return false, err
	}
	log.Info("tags_applied", "resource", res.ID, "count", len(tagMap))
	return false, nil
}

func (p *Processor) now() int64 {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return timeNow()
}

// dedupeKey hashes the message body; identical EventBridge deliveries produce
// identical bodies, so a content hash is the right dedupe key (message IDs
// differ across redeliveries).
func dedupeKey(body string) string {
	h := fnv64a(body)
	return fmt.Sprintf("%016x", h)
}

// fnv64a is a tiny FNV-1a hash to avoid pulling in another dependency.
func fnv64a(s string) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	h := uint64(offset)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime
	}
	return h
}

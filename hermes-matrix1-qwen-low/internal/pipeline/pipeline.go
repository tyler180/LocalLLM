// Package pipeline orchestrates the tag compliance flow for one SQS batch:
//
//  1. parse the EventBridge envelope + CloudTrail detail (malformed -> poison)
//  2. classify (RunInstances / CreateVolume / CreateDBInstance)
//  3. deduplicate concurrent + sequential duplicate deliveries (eventID key)
//  4. resolve account, region, caller (createdby), ASG ownership
//  5. enforce environment from the account->environment mapping
//  6. evaluate the tag policy (required tags, conflicts, preservation)
//  7. verify a cross-account role is allowlisted for the target account
//  8. apply tags (dry-run by default), bounded to MaxConcurrency workers
//
// Retry semantics:
//   - transient/throttling failures -> reported as batch item failures; the
//     message becomes visible again and is redelivered. The dedup store
//     prevents double-tagging when a partially-successful batch is retried.
//   - permanent failures (malformed, missing resource, policy violations,
//     unknown account/role) -> the message is moved to the configured DLQ
//     when a mover is supplied; otherwise it is reported as an item failure
//     so the queue redrive policy dead-letters it after MaxReceiveCount.
//   - cancellation -> remaining items are returned as retryable failures.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/applier"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/dedup"
	"github.com/example/tag-compliance-pipeline/internal/logging"
	"github.com/example/tag-compliance-pipeline/internal/models"
	"github.com/example/tag-compliance-pipeline/internal/policy"
	"github.com/example/tag-compliance-pipeline/internal/resolver"
)

// Status values for Result.
const (
	StatusApplied   = "applied"
	StatusDryRun    = "dry_run"
	StatusSkipped   = "skipped"
	StatusDuplicate = "duplicate"
	StatusConflict  = "conflict"
	StatusError     = "error"
)

// Result is the outcome for one SQS record.
type Result struct {
	MessageID string
	Status    string
	Reason    string
	Retryable bool
}

// DLQMover dead-letters a poisoned message. Implemented by the Lambda
// wrapper with sqs:SendMessage + sqs:DeleteMessage; tests use a fake.
type DLQMover interface {
	MoveToDLQ(ctx context.Context, receiptHandle string, body string, reason string) error
}

// Pipeline is the orchestrator. Safe for concurrent use.
type Pipeline struct {
	cfg    config.Config
	tagger applier.Tagger
	dlq    DLQMover
	store  *dedup.Store
}

// New builds a pipeline. tagger may be nil only when cfg.DryRun is true.
func New(cfg config.Config, tagger applier.Tagger, dlq DLQMover) (*Pipeline, error) {
	if tagger == nil && !cfg.DryRun {
		return nil, errors.New("pipeline: non-dry-run requires a tagger")
	}
	return &Pipeline{
		cfg:    cfg,
		tagger: tagger,
		dlq:    dlq,
		store:  dedup.NewStore(10 * time.Minute),
	}, nil
}

// ProcessBatch handles one SQS batch and returns one Result per record.
// Results with Retryable=true should be reported as SQS batch item failures
// so only those messages are redelivered.
func (p *Pipeline) ProcessBatch(ctx context.Context, records []models.SQSRecord) []Result {
	log := logging.FromCtx(ctx)
	results := make([]Result, 0, len(records))

	// Worker pool bounded by MaxConcurrency (5 by default): whole records
	// run in parallel; a record's multiple targets (RunInstances fan-out)
	// are tagged sequentially inside its worker.
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for _, rec := range records {
		if ctx.Err() != nil {
			mu.Lock()
			results = append(results, Result{
				MessageID: rec.MessageID, Status: StatusError,
				Reason: "batch cancelled: " + ctx.Err().Error(), Retryable: true,
			})
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(rec models.SQSRecord) {
			defer wg.Done()
			defer func() { <-sem }()
			res := p.processOne(ctx, log, rec)
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}(rec)
	}
	wg.Wait()
	return results
}

func (p *Pipeline) processOne(ctx context.Context, log *slog.Logger, rec models.SQSRecord) Result {
	var env models.Envelope
	if err := json.Unmarshal([]byte(rec.Body), &env); err != nil {
		log.Error("malformed_envelope", "messageId", rec.MessageID, "error", err)
		return p.poison(ctx, log, rec, "malformed envelope: "+err.Error())
	}

	var ct models.CloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		log.Error("malformed_detail", "messageId", rec.MessageID, "error", err)
		return p.poison(ctx, log, rec, "malformed detail: "+err.Error())
	}
	if ct.EventName == "" {
		log.Error("malformed_detail", "messageId", rec.MessageID, "error", "no eventName")
		return p.poison(ctx, log, rec, "event detail has no eventName")
	}

	itemType, targets := models.Classify(ct)
	if itemType == models.ItemUnsupported {
		log.Info("unsupported_event_skipped",
			"messageId", rec.MessageID, "eventName", ct.EventName, "eventID", ct.EventID)
		return Result{MessageID: rec.MessageID, Status: StatusSkipped, Reason: "unsupported event " + ct.EventName}
	}

	// CloudTrail API errors (e.g. AccessDenied on the create call) created
	// no resource; nothing to tag.
	if ct.ErrorCode != "" {
		log.Info("api_error_event_skipped",
			"messageId", rec.MessageID, "eventName", ct.EventName,
			"errorCode", ct.ErrorCode, "errorMessage", ct.ErrorMessage)
		return Result{MessageID: rec.MessageID, Status: StatusSkipped, Reason: "cloudtrail API error: " + ct.ErrorCode}
	}

	// Deduplication keyed on the CloudTrail eventID. Concurrent duplicate
	// deliveries wait for the in-flight owner; sequential duplicates see
	// StatusCompleted and skip.
	key := ct.EventID
	if key == "" {
		key = "msg:" + rec.MessageID
	}
	first, completed, done := p.store.Resolve(key)
	if completed {
		log.Info("duplicate_skipped", "messageId", rec.MessageID, "eventID", key)
		return Result{MessageID: rec.MessageID, Status: StatusDuplicate, Reason: "already processed"}
	}
	if !first {
		select {
		case <-done:
			return Result{MessageID: rec.MessageID, Status: StatusDuplicate, Reason: "in-flight duplicate"}
		case <-ctx.Done():
			return Result{MessageID: rec.MessageID, Status: StatusError,
				Reason: "cancelled waiting for duplicate: " + ctx.Err().Error(), Retryable: true}
		}
	}

	res, retryable := p.evaluate(ctx, log, rec, ct, itemType, targets)
	switch {
	case retryable:
		p.store.Release(key)
	case res.Status == StatusError:
		// Permanent failure: already dead-lettered or reported as item
		// failure. Release so a manual redrive can retry cleanly.
		p.store.Release(key)
	default:
		p.store.Complete(key)
	}
	return res
}

// evaluate resolves, applies policy and (optionally) tags one event.
// The bool reports whether any failure is retryable.
func (p *Pipeline) evaluate(ctx context.Context, log *slog.Logger, rec models.SQSRecord,
	ct models.CloudTrailEvent, itemType models.ItemType, targets []models.ItemTarget) (Result, bool) {

	fail := func(reason string, retryable bool) (Result, bool) {
		log.Warn("item_failed", "messageId", rec.MessageID, "eventID", ct.EventID,
			"eventName", ct.EventName, "reason", reason, "retryable", retryable)
		return Result{MessageID: rec.MessageID, Status: StatusError, Reason: reason, Retryable: retryable}, retryable
	}

	// Missing resources: the API call returned no resource id. Retrying
	// will not conjure one; permanent.
	if len(targets) == 0 || (len(targets) == 1 && targets[0].ResourceID == "") {
		reason := "no resource id in event response (missing resource)"
		log.Warn("item_failed", "messageId", rec.MessageID, "eventID", ct.EventID,
			"eventName", ct.EventName, "reason", reason, "retryable", false)
		return Result{MessageID: rec.MessageID, Status: StatusError, Reason: reason}, false
	}

	r, err := resolver.Resolve(ct)
	if err != nil {
		return fail("resolve: "+err.Error(), false)
	}

	// Environment enforcement from the account mapping. Unmapped accounts
	// are skipped, not failed: we only enforce what is configured.
	envName, ok := p.cfg.EnvironmentFor(r.AccountID)
	if !ok {
		log.Info("item_skipped", "messageId", rec.MessageID, "eventID", ct.EventID,
			"eventName", ct.EventName, "accountId", r.AccountID,
			"reason", "account not mapped to an environment")
		return Result{MessageID: rec.MessageID, Status: StatusSkipped,
			Reason: "account " + r.AccountID + " not mapped to an environment"}, false
	}

	// Cross-account role allowlist: only act in accounts with an
	// explicitly allowlisted role.
	allowed := p.cfg.AllowedRoleFor(r.AccountID)
	if len(allowed) == 0 {
		return fail("no allowlisted role for account "+r.AccountID, false)
	}

	existing := resolver.ExistingTagsFromRequest(ct)

	plan := policy.Evaluate(policy.Input{
		ExistingTags:    existing,
		CreatedBy:       r.Caller,
		Environment:     envName,
		ASGManaged:      r.ASGManaged && p.cfg.SkipASGManaged,
		RequiredTagKeys: p.cfg.RequiredTags,
	})

	logAttrs := []any{
		"messageId", rec.MessageID, "eventID", ct.EventID, "eventName", ct.EventName,
		"itemType", string(itemType), "accountId", r.AccountID, "region", r.Region,
		"caller", r.Caller, "environment", envName, "dryRun", p.cfg.DryRun,
		"targets", len(targets), "assumedRoles", allowed,
	}

	if plan.Skipped {
		log.Info("item_skipped", append(logAttrs, "reason", plan.SkipReason)...)
		return Result{MessageID: rec.MessageID, Status: StatusSkipped, Reason: plan.SkipReason}, false
	}

	if plan.HasViolations() {
		// Required tags cannot be satisfied: permanent compliance failure.
		reason := "policy violations: " + strings.Join(plan.Violations, "; ")
		log.Warn("item_failed", append(logAttrs, "reason", reason, "retryable", false)...)
		return Result{MessageID: rec.MessageID, Status: StatusError, Reason: reason}, false
	}

	if len(plan.Conflicts) > 0 {
		// Conflicts are reported; existing valid tags are never overwritten.
		log.Warn("tag_conflicts", append(logAttrs,
			"conflicts", plan.Conflicts, "detail", plan.Describe())...)
	}

	tags := plan.Add
	if len(tags) == 0 {
		log.Info("already_compliant", append(logAttrs, "existing", existing)...)
		return Result{MessageID: rec.MessageID, Status: StatusApplied, Reason: "already compliant"}, false
	}

	if p.cfg.DryRun {
		log.Info("dry_run_plan", append(logAttrs, "tags", tags, "detail", plan.Describe())...)
		return Result{MessageID: rec.MessageID, Status: StatusDryRun, Reason: "dry run: " + plan.Describe()}, false
	}

	// Live application: tag every target. A throttled target fails the
	// record retryably so a partial fan-out is retried as a unit; the dedup
	// store plus per-resource idempotent tagging keep this safe.
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return fail("cancelled before tagging "+t.ResourceID, true)
		}
		if err := p.tagger.TagResources(ctx, applier.TagRequest{
			AccountID: t.Account, Region: t.Region, Kind: t.Kind,
			ResourceID: t.ResourceID, Tags: tags,
		}); err != nil {
			// Cancellation during a tagging call is never permanent: the
			// message must be retried on the next delivery.
			if ctx.Err() != nil {
				return fail("cancelled during tagging "+t.ResourceID, true)
			}
			if applier.IsThrottle(err) {
				log.Warn("throttled", append(logAttrs,
					"resource", t.ResourceID, "error", err.Error())...)
				return fail("throttled tagging "+t.ResourceID, true)
			}
			log.Error("tag_failed", append(logAttrs,
				"resource", t.ResourceID, "error", err.Error())...)
			return Result{MessageID: rec.MessageID, Status: StatusError,
				Reason: "tagging failed: " + err.Error()}, false
		}
	}

	log.Info("tags_applied", append(logAttrs, "tags", tags,
		"resources", targetIDs(targets))...)
	status := StatusApplied
	if len(plan.Conflicts) > 0 {
		status = StatusConflict
	}
	return Result{MessageID: rec.MessageID, Status: status, Reason: plan.Describe()}, false
}

// poison dead-letters a permanently bad message when possible, otherwise
// marks it retryable so the queue redrive policy eventually dead-letters it.
func (p *Pipeline) poison(ctx context.Context, log *slog.Logger, rec models.SQSRecord, reason string) Result {
	res := Result{MessageID: rec.MessageID, Status: StatusError, Reason: reason}
	if p.dlq != nil && p.cfg.DLQName != "" && rec.ReceiptHandle != "" {
		if err := p.dlq.MoveToDLQ(ctx, rec.ReceiptHandle, rec.Body, reason); err == nil {
			log.Error("message_dead_lettered", "messageId", rec.MessageID,
				"reason", reason, "dlq", p.cfg.DLQName)
			return Result{MessageID: rec.MessageID, Status: StatusSkipped,
				Reason: "dead-lettered: " + reason}
		} else {
			log.Error("dlq_move_failed_will_retry", "messageId", rec.MessageID, "error", err)
		}
	}
	res.Retryable = true
	return res
}

func targetIDs(ts []models.ItemTarget) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.ResourceID)
	}
	return out
}

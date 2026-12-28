// Package pipeline implements the core tag-compliance processing: parsing an
// SQS batch, deduplicating events, enforcing the tag policy with bounded
// concurrency, and classifying outcomes for partial batch failure reporting.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/example/tag-compliance/internal/awsclient"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/events"
	"github.com/example/tag-compliance/internal/pipelineerr"
	"github.com/example/tag-compliance/internal/policy"
)

// Outcome describes how one SQS message was handled.
type Outcome string

const (
	// OutcomeTagged: required tags were written.
	OutcomeTagged Outcome = "tagged"
	// OutcomeCompliant: resource already carried all required tags.
	OutcomeCompliant Outcome = "compliant"
	// OutcomeConflict: existing required tags differ from policy; preserved.
	OutcomeConflict Outcome = "conflict"
	// OutcomeDryRun: policy evaluated, no writes performed.
	OutcomeDryRun Outcome = "dry-run"
	// OutcomeSkippedASG: Auto Scaling managed; left untouched.
	OutcomeSkippedASG Outcome = "skipped-asg"
	// OutcomeSkippedFailedAPI: the CloudTrail API call itself failed.
	OutcomeSkippedFailedAPI Outcome = "skipped-failed-api"
	// OutcomeDuplicate: event id seen recently; suppressed.
	OutcomeDuplicate Outcome = "duplicate"
	// OutcomeUnsupported: event outside pipeline scope.
	OutcomeUnsupported Outcome = "unsupported"
	// OutcomeMalformed: payload could not be parsed.
	OutcomeMalformed Outcome = "malformed"
	// OutcomeMissingResource: resource no longer exists.
	OutcomeMissingResource Outcome = "missing-resource"
	// OutcomeError: processing failed; retryable unless noted.
	OutcomeError Outcome = "error"
)

// MessageResult is the per-message processing result.
type MessageResult struct {
	MessageID string
	Outcome   Outcome
	EventID   string
	AccountID string
	Region    string
	Kind      string
	// Detail carries conflicts, errors, or skip reasons.
	Detail string
	// Retryable marks outcomes that should fail the batch item.
	Retryable bool
	// Writes counts tag write operations performed (0 in dry-run).
	Writes int
}

// ResourceRequest is one resource to evaluate/tag from a parsed event.
type ResourceRequest struct {
	Kind       awsclient.ResourceKind
	ResourceID string
	Event      *events.Event
}

// Processor wires config, policy, resolution and logging together.
type Processor struct {
	cfg      *config.Config
	pol      *policy.Policy
	resolver awsclient.AccountResolver
	logger   *slog.Logger
	dedupe   *dedupeCache
	now      func() time.Time
}

// New builds a Processor.
func New(cfg *config.Config, resolver awsclient.AccountResolver, logger *slog.Logger) *Processor {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	return &Processor{
		cfg:      cfg,
		pol:      &policy.Policy{AccountEnvMap: cfg.AccountEnvMap, ManagedBy: cfg.ManagedBy},
		resolver: resolver,
		logger:   logger,
		dedupe:   newDedupeCache(cfg.DedupeTTL, config.DefaultDedupeMaxEntries),
		now:      time.Now,
	}
}

type defaultWriter struct{}

func (defaultWriter) Write(p []byte) (int, error) { return len(p), nil }

// ProcessBatch processes an SQS batch with concurrency bounded by
// cfg.MaxConcurrency (hard-capped at config.MaxAllowedConcurrency). It
// returns one result per message, in input order. A cancelled context stops
// work promptly: in-flight messages finish, unstarted ones are marked
// retryable errors so they are redelivered.
func (p *Processor) ProcessBatch(ctx context.Context, batch []SQSMessage) []MessageResult {
	results := make([]MessageResult, len(batch))
	if len(batch) == 0 {
		return results
	}

	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	for i, msg := range batch {
		if ctx.Err() != nil {
			results[i] = MessageResult{
				MessageID: msg.MessageID,
				Outcome:   OutcomeError,
				Detail:    "batch cancelled before processing: " + ctx.Err().Error(),
				Retryable: true,
			}
			continue
		}
		wg.Add(1)
		go func(idx int, m SQSMessage) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = MessageResult{
					MessageID: m.MessageID,
					Outcome:   OutcomeError,
					Detail:    "batch cancelled while awaiting concurrency slot: " + ctx.Err().Error(),
					Retryable: true,
				}
				return
			}
			results[idx] = p.processMessage(ctx, m)
		}(i, msg)
	}
	wg.Wait()
	return results
}

// SQSMessage is the subset of an SQS record the processor needs.
type SQSMessage struct {
	MessageID string
	Body      string
}

func (p *Processor) processMessage(ctx context.Context, msg SQSMessage) MessageResult {
	res := MessageResult{MessageID: msg.MessageID}

	evt, err := events.Parse([]byte(msg.Body))
	if err != nil {
		if errors.Is(err, events.ErrUnsupported) {
			p.logger.Info("unsupported event skipped",
				"message_id", msg.MessageID, "reason", err.Error())
			res.Outcome = OutcomeUnsupported
			res.Detail = err.Error()
			return res
		}
		p.logger.Error("malformed event",
			"message_id", msg.MessageID, "error", err.Error())
		res.Outcome = OutcomeMalformed
		res.Detail = err.Error()
		return res
	}

	res.EventID = evt.EventID
	res.AccountID = evt.AccountID
	res.Region = evt.Region
	res.Kind = evt.Kind.String()

	logAttrs := []any{
		"message_id", msg.MessageID,
		"event_id", evt.EventID,
		"account", evt.AccountID,
		"region", evt.Region,
		"event", evt.Kind.String(),
		"caller", evt.Caller,
		"resources", len(evt.ResourceIDs),
	}

	if evt.Failed {
		p.logger.Warn("cloudtrail api call failed; nothing to tag", append(logAttrs,
			"error_code", evt.Raw.ErrorCode, "error_message", evt.Raw.ErrorMessage)...)
		res.Outcome = OutcomeSkippedFailedAPI
		res.Detail = evt.Raw.ErrorCode
		return res
	}

	if !p.dedupe.claim(evt.EventID) {
		p.logger.Info("duplicate event suppressed", logAttrs...)
		res.Outcome = OutcomeDuplicate
		res.Detail = "event id seen within dedupe window"
		return res
	}

	if evt.ASGManaged {
		p.logger.Info("auto scaling managed launch; skipping", logAttrs...)
		res.Outcome = OutcomeSkippedASG
		res.Detail = "aws:autoscaling:groupName present in tagSpecifications"
		return res
	}

	if len(evt.ResourceIDs) == 0 {
		p.logger.Warn("event produced no resource ids; treating as missing", logAttrs...)
		res.Outcome = OutcomeMissingResource
		res.Detail = "no resource ids in responseElements"
		return res
	}

	desired, err := p.pol.DesiredTags(evt.AccountID, evt.Caller)
	if err != nil {
		// Unmapped account: operator must fix config; retry via DLQ path so
		// the message is not silently lost.
		p.dedupe.release(evt.EventID)
		p.logger.Error("policy evaluation failed", append(logAttrs, "error", err.Error())...)
		res.Outcome = OutcomeError
		res.Detail = err.Error()
		res.Retryable = true
		return res
	}

	writer, err := p.resolver.TagWriterFor(evt.AccountID, evt.Region)
	if err != nil {
		class := pipelineerr.Classify(err)
		if class == pipelineerr.ClassRetryable {
			p.dedupe.release(evt.EventID)
		}
		p.logger.Error("account resolution failed", append(logAttrs,
			"error", err.Error(), "classification", class.String())...)
		res.Outcome = OutcomeError
		res.Detail = err.Error()
		res.Retryable = class == pipelineerr.ClassRetryable
		return res
	}

	requestTags := events.RequestTags(evt.Raw)

	var outcome Outcome
	var detail []string
	var writeErr error
	writes := 0

	for _, rid := range evt.ResourceIDs {
		if ctx.Err() != nil {
			res.Outcome = OutcomeError
			res.Detail = "cancelled mid-resource: " + ctx.Err().Error()
			res.Retryable = true
			return res
		}

		existing, err := writer.GetTags(ctx, kindFor(evt.Kind), rid)
		if err != nil {
			if pipelineerr.Classify(err) == pipelineerr.ClassMissingResource {
				p.logger.Warn("resource missing; skipping", append(logAttrs,
					"resource", rid, "error", err.Error())...)
				outcome = OutcomeMissingResource
				detail = append(detail, fmt.Sprintf("%s missing", rid))
				continue
			}
			writeErr = err
			outcome = OutcomeError
			detail = append(detail, fmt.Sprintf("%s: get tags failed: %v", rid, err))
			break
		}

		// Tags supplied at creation time count as existing state.
		merged := map[string]string{}
		for k, v := range existing {
			merged[k] = v
		}
		for k, v := range requestTags {
			if _, ok := merged[k]; !ok {
				merged[k] = v
			}
		}

		plan := policy.Merge(rid, merged, desired)
		if len(plan.Conflicts) > 0 {
			for _, c := range plan.Conflicts {
				detail = append(detail, fmt.Sprintf("conflict %s on %s: existing=%q desired=%q (preserved)",
					c.Key, c.ResourceID, c.Existing, c.Desired))
			}
			p.logger.Warn("tag conflict preserved", append(logAttrs,
				"resource", rid, "conflicts", len(plan.Conflicts))...)
			if outcome != OutcomeError {
				outcome = OutcomeConflict
			}
		}

		// Carry forward user-supplied request tags that are not already on
		// the resource and not governed by the policy (policy wins on
		// conflicts, which Merge already reported above).
		for k, v := range requestTags {
			if _, governed := desired[k]; governed {
				continue
			}
			if _, exists := existing[k]; exists {
				continue
			}
			if _, already := plan.Add[k]; !already {
				plan.Add[k] = v
			}
		}

		if !plan.NeedsWrite() {
			if outcome == "" {
				outcome = OutcomeCompliant
			}
			continue
		}

		if p.cfg.DryRun {
			if outcome == "" || outcome == OutcomeCompliant {
				outcome = OutcomeDryRun
			}
			detail = append(detail, fmt.Sprintf("dry-run would add %d tags to %s", len(plan.Add), rid))
			continue
		}

		if err := writer.ApplyTags(ctx, kindFor(evt.Kind), rid, plan.Add); err != nil {
			if pipelineerr.Classify(err) == pipelineerr.ClassMissingResource {
				p.logger.Warn("resource vanished before tagging; skipping", append(logAttrs,
					"resource", rid, "error", err.Error())...)
				outcome = OutcomeMissingResource
				detail = append(detail, fmt.Sprintf("%s missing", rid))
				continue
			}
			writeErr = err
			outcome = OutcomeError
			detail = append(detail, fmt.Sprintf("%s: apply tags failed: %v", rid, err))
			break
		}
		writes++
		if outcome == "" || outcome == OutcomeCompliant || outcome == OutcomeDryRun {
			outcome = OutcomeTagged
		}
	}

	if writeErr != nil {
		class := pipelineerr.Classify(writeErr)
		p.logger.Error("tag write failed", append(logAttrs,
			"error", writeErr.Error(), "classification", class.String())...)
		res.Outcome = OutcomeError
		res.Detail = joinDetails(detail)
		res.Retryable = class == pipelineerr.ClassRetryable || class == pipelineerr.Unknown
		res.Writes = writes
		if res.Retryable {
			// Do not mark the event as seen so redelivery reprocesses it.
			p.dedupe.release(evt.EventID)
		}
		return res
	}

	if outcome == "" {
		outcome = OutcomeCompliant
	}
	p.logger.Info("event processed", append(logAttrs,
		"outcome", string(outcome), "writes", writes, "detail", joinDetails(detail))...)
	res.Outcome = outcome
	res.Detail = joinDetails(detail)
	res.Writes = writes
	return res
}

func kindFor(k events.Kind) awsclient.ResourceKind {
	switch k {
	case events.KindRunInstances:
		return awsclient.KindInstance
	case events.KindCreateVolume:
		return awsclient.KindVolume
	case events.KindCreateDBInstance:
		return awsclient.KindDBInstance
	default:
		return awsclient.ResourceKind("unknown")
	}
}

func joinDetails(d []string) string {
	if len(d) == 0 {
		return ""
	}
	sort.Strings(d)
	out := ""
	for i, s := range d {
		if i > 0 {
			out += "; "
		}
		out += s
	}
	return out
}

// ---------------------------------------------------------------------------
// Dedupe cache
// ---------------------------------------------------------------------------

type dedupeEntry struct{ expires time.Time }

type dedupeCache struct {
	mu       sync.Mutex
	entries  map[string]dedupeEntry
	ttl      time.Duration
	maxEntry int
	order    []string // insertion order for eviction (approximate LRU)
}

func newDedupeCache(ttl time.Duration, maxEntries int) *dedupeCache {
	return &dedupeCache{
		entries:  map[string]dedupeEntry{},
		ttl:      ttl,
		maxEntry: maxEntries,
	}
}

// seen reports whether eventID was marked within the TTL window. It does not
// mark the id; call mark after successful processing.
func (c *dedupeCache) seen(eventID string) bool {
	if eventID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[eventID]
	if !ok {
		return false
	}
	if time.Now().After(e.expires) {
		delete(c.entries, eventID)
		return false
	}
	return true
}

// claim atomically marks eventID as in-flight/processed. It returns false
// if the id was already claimed within the TTL window, which suppresses
// duplicate delivery (including concurrent duplicates of the same event).
func (c *dedupeCache) claim(eventID string) bool {
	if eventID == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[eventID]; ok && !time.Now().After(e.expires) {
		return false
	}
	if _, exists := c.entries[eventID]; !exists {
		c.order = append(c.order, eventID)
	}
	c.entries[eventID] = dedupeEntry{expires: time.Now().Add(c.ttl)}
	c.evictLocked()
	return true
}

// mark records eventID as processed.
func (c *dedupeCache) mark(eventID string) {
	if eventID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[eventID]; !exists {
		c.order = append(c.order, eventID)
	}
	c.entries[eventID] = dedupeEntry{expires: time.Now().Add(c.ttl)}
	c.evictLocked()
}

// release forgets eventID so a retry can reprocess it.
func (c *dedupeCache) release(eventID string) {
	if eventID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, eventID)
}

func (c *dedupeCache) evictLocked() {
	for len(c.order) > c.maxEntry {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

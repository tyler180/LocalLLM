// Package pipeline orchestrates the tag-compliance flow:
//
//	SQS batch -> parse/validate -> plan (pure) -> apply (bounded
//	concurrency) -> partial batch failure report.
//
// It is transport-agnostic: the SQS wiring lives in cmd/, while this
// package only sees message bodies and returns per-message results. That
// keeps the whole decision path unit-testable offline.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tagging"
)

// MessageStatus is the per-message outcome reported back to SQS.
type MessageStatus string

const (
	// StatusProcessed: handled (applied, dry-run planned, or intentionally
	// skipped/acked: malformed, failed API call, duplicate, ASG-managed).
	StatusProcessed MessageStatus = "PROCESSED"
	// StatusRetry: transient failure (throttling, network); the message
	// should be returned to the queue for redelivery (partial batch
	// failure) and eventually land on the DLQ after maxReceiveCount.
	StatusRetry MessageStatus = "RETRY"
	// StatusPoison: permanent failure (e.g. repeated plan errors); acked
	// so it does not block the queue, but logged loudly for DLQ triage.
	StatusPoison MessageStatus = "POISON"
)

// MessageResult is the per-message report.
type MessageResult struct {
	MessageID       string
	Status          MessageStatus
	Reason          string
	Violations      []tagging.Violation
	ResourcesTagged int
}

// EventSink receives structured audit records (one per processed event).
// In production this writes to CloudWatch Logs; tests capture in memory.
type EventSink interface {
	Emit(ctx context.Context, rec AuditRecord)
}

// AuditRecord is the structured log emitted per event.
type AuditRecord struct {
	EventID     string            `json:"eventId"`
	EventName   string            `json:"eventName"`
	Account     string            `json:"account"`
	Region      string            `json:"region"`
	Caller      string            `json:"caller"`
	DryRun      bool              `json:"dryRun"`
	Status      MessageStatus     `json:"status"`
	Reason      string            `json:"reason,omitempty"`
	Resources   []string          `json:"resources,omitempty"`
	TagsApplied map[string]string `json:"tagsApplied,omitempty"`
	Violations  []string          `json:"violations,omitempty"`
	DurationMS  int64             `json:"durationMs"`
}

// Handler processes SQS message bodies.
type Handler struct {
	cfg     *config.Config
	log     *slog.Logger
	sink    EventSink
	factory ClientResolver
	dedup   *DedupCache
	now     func() time.Time
}

// ClientResolver resolves a TagClient for a resource (account/region aware,
// assuming cross-account roles as needed). Implementations must be safe
// for concurrent use.
type ClientResolver interface {
	Resolve(ctx context.Context, r events.ResourceRef) (tagging.TagClient, error)
}

// NewHandler builds a Handler.
func NewHandler(cfg *config.Config, log *slog.Logger, sink EventSink, factory ClientResolver) *Handler {
	return &Handler{
		cfg:     cfg,
		log:     log,
		sink:    sink,
		factory: factory,
		dedup:   NewDedupCache(10 * time.Minute),
		now:     time.Now,
	}
}

// ProcessBatch processes a batch of raw SQS message bodies with bounded
// concurrency (cfg.MaxConcurrency) and respects ctx cancellation. It
// returns one MessageResult per input message, in input order.
//
// Retry semantics:
//   - StatusRetry messages must NOT be acked; the caller reports them as
//     partial batch failures so SQS redelivers them. Throttling and
//     transient AWS errors map to StatusRetry.
//   - Malformed messages, failed API calls (errorCode present), unknown
//     event types, and duplicates are acked (StatusProcessed) because
//     retrying cannot fix them.
//   - Permanent internal errors map to StatusPoison (acked, loud log) to
//     avoid head-of-line blocking; operators triage via logs/DLQ.
func (h *Handler) ProcessBatch(ctx context.Context, messageIDs []string, bodies [][]byte) []MessageResult {
	results := make([]MessageResult, len(bodies))
	sem := make(chan struct{}, h.cfg.MaxConcurrency)
	var wg sync.WaitGroup

	for i, body := range bodies {
		if ctx.Err() != nil {
			// Cancellation: everything not yet processed is a retry.
			for j := i; j < len(bodies); j++ {
				results[j] = MessageResult{MessageID: messageIDs[j], Status: StatusRetry, Reason: "batch cancelled: " + ctx.Err().Error()}
			}
			break
		}
		wg.Add(1)
		go func(i int, body []byte) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				results[i] = MessageResult{MessageID: messageIDs[i], Status: StatusRetry, Reason: "cancelled before processing"}
				return
			case sem <- struct{}{}:
				defer func() { <-sem }()
			}
			results[i] = h.processOne(ctx, messageIDs[i], body)
		}(i, body)
	}
	wg.Wait()
	return results
}

func (h *Handler) processOne(ctx context.Context, messageID string, body []byte) MessageResult {
	start := h.now()
	res := MessageResult{MessageID: messageID}

	ev, err := events.Parse(body)
	if err != nil {
		if errors.Is(err, events.ErrMalformed) {
			h.log.Error("malformed message, acking without retry", "messageId", messageID, "err", err)
			res.Status = StatusProcessed
			res.Reason = "malformed: " + err.Error()
			h.emit(ctx, ev, res, nil, start)
			return res
		}
		h.log.Error("unexpected parse error, treating as poison", "messageId", messageID, "err", err)
		res.Status = StatusPoison
		res.Reason = err.Error()
		h.emit(ctx, ev, res, nil, start)
		return res
	}

	// Failed API calls create no resources: ack.
	if ev.IsFailedCall() {
		res.Status = StatusProcessed
		res.Reason = fmt.Sprintf("failed api call %s: %s", ev.ErrorCode, ev.ErrorMessage)
		h.log.Info("acking failed API call", "eventId", ev.EventID, "errorCode", ev.ErrorCode)
		h.emit(ctx, ev, res, nil, start)
		return res
	}

	// Duplicate suppression: same eventID seen recently within this
	// Lambda instance. Tagging is idempotent, but skipping avoids churn
	// and log noise on SQS at-least-once redeliveries. CheckAndRecord is
	// atomic so concurrent duplicate deliveries have exactly one winner.
	if ev.EventID != "" && !h.dedup.CheckAndRecord(ev.EventID) {
		res.Status = StatusProcessed
		res.Reason = "duplicate event suppressed"
		h.log.Info("duplicate event suppressed", "eventId", ev.EventID, "messageId", messageID)
		h.emit(ctx, ev, res, nil, start)
		return res
	}

	resources, err := ev.CreatedResources()
	if err != nil {
		// Unsupported event types and events with no parseable resource
		// ids are permanent: ack + loud log.
		res.Status = StatusProcessed
		res.Reason = "no resources / unsupported: " + err.Error()
		h.log.Warn("acking event without resources", "eventId", ev.EventID, "eventName", ev.EventName, "err", err)
		h.emit(ctx, ev, res, nil, start)
		return res
	}

	in := tagging.PlanInput{
		Event:                 ev,
		Resources:             resources,
		EnvironmentForAccount: h.cfg.EnvironmentForAccount,
		RoleAllowed:           h.cfg.RoleAllowed,
		DefaultManagedBy:      h.cfg.DefaultManagedBy,
		OverwriteConflicts:    h.cfg.OverwriteConflicts,
		CrossAccountRoleName:  h.cfg.CrossAccountRoleName,
		HomeAccount:           h.cfg.HomeAccount,
		ExistingTags: func(ctx context.Context, r events.ResourceRef) (tagging.TagSet, error) {
			client, err := h.factory.Resolve(ctx, r)
			if err != nil {
				return nil, err
			}
			return client.GetTags(ctx, r)
		},
	}

	outcomes, err := tagging.Plan(ctx, in)
	if err != nil {
		// Planning failed (e.g. describe API error). Throttling here is
		// retryable; anything else is poison to avoid blocking the queue.
		res.Status = StatusRetry
		res.Reason = "plan error: " + err.Error()
		h.log.Error("plan failed", "eventId", ev.EventID, "err", err)
		h.emit(ctx, ev, res, nil, start)
		return res
	}

	// Collect violations for reporting. Missing-resource violations are
	// permanent (acked); throttling during apply is retried below.
	for _, o := range outcomes {
		res.Violations = append(res.Violations, o.Violations...)
	}

	// Apply (or dry-run plan).
	applyRes := h.applyOrPlan(ctx, outcomes)
	res.ResourcesTagged = applyRes.tagged
	if applyRes.throttle {
		res.Status = StatusRetry
		res.Reason = "throttled while applying tags"
	} else {
		res.Status = StatusProcessed
		if h.cfg.DryRun {
			res.Reason = "dry-run: planned only"
		}
	}

	h.emit(ctx, ev, res, outcomes, start)
	for _, v := range res.Violations {
		h.log.Warn("compliance violation",
			"eventId", ev.EventID, "kind", string(v.Kind),
			"service", v.Resource.Service, "resource", v.Resource.ID, "detail", v.Detail)
	}
	return res
}

type applyResult struct {
	tagged   int
	throttle bool
}

func (h *Handler) applyOrPlan(ctx context.Context, outcomes []tagging.Outcome) applyResult {
	var ar applyResult

	if h.cfg.DryRun {
		for _, o := range outcomes {
			if o.Skipped {
				h.log.Info("dry-run skip", "resource", o.Resource.ID, "why", o.SkippedWhy)
				continue
			}
			if len(o.TagsToApply) == 0 {
				continue
			}
			ar.tagged++
			h.log.Info("dry-run would apply tags",
				"resource", o.Resource.ID, "account", o.Resource.Account,
				"region", o.Resource.Region, "tags", keysJSON(o.TagsToApply))
		}
		return ar
	}

	// Resolve one client per resource (cached internally per account).
	type job struct {
		outcome tagging.Outcome
		client  tagging.TagClient
	}
	var jobs []job
	for _, o := range outcomes {
		if o.Skipped || len(o.TagsToApply) == 0 {
			continue
		}
		client, err := h.factory.Resolve(ctx, o.Resource)
		if err != nil {
			h.log.Error("client resolve failed", "resource", o.Resource.ID, "err", err)
			continue
		}
		jobs = append(jobs, job{outcome: o, client: client})
	}

	// Apply with bounded concurrency; accumulate results locally so the
	// caller can merge them into the (non-thread-safe) MessageResult once.
	sem := make(chan struct{}, h.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				return
			case sem <- struct{}{}:
				defer func() { <-sem }()
			}
			err := j.client.ApplyTags(ctx, j.outcome.Resource, j.outcome.TagsToApply)
			if err != nil {
				if isThrottle(err) {
					h.log.Warn("throttled applying tags", "resource", j.outcome.Resource.ID, "err", err)
					mu.Lock()
					ar.throttle = true
					mu.Unlock()
					return
				}
				h.log.Error("apply tags failed", "resource", j.outcome.Resource.ID, "err", err)
				return
			}
			mu.Lock()
			ar.tagged++
			mu.Unlock()
			h.log.Info("applied tags",
				"resource", j.outcome.Resource.ID,
				"account", j.outcome.Resource.Account,
				"region", j.outcome.Resource.Region,
				"tags", keysJSON(j.outcome.TagsToApply))
		}(j)
	}
	wg.Wait()
	return ar
}

func (h *Handler) emit(ctx context.Context, ev *events.Event, res MessageResult, outcomes []tagging.Outcome, start time.Time) {
	if h.sink == nil {
		return
	}
	rec := AuditRecord{
		Status:     res.Status,
		Reason:     res.Reason,
		DurationMS: h.now().Sub(start).Milliseconds(),
	}
	if ev != nil {
		rec.EventID = ev.EventID
		rec.EventName = ev.EventName
		rec.Account = ev.Account
		rec.Region = ev.Region
		rec.Caller = events.DerivedCreatedBy(ev.Caller)
	}
	rec.DryRun = h.cfg.DryRun
	for _, v := range res.Violations {
		rec.Violations = append(rec.Violations, v.String())
	}
	if outcomes != nil {
		for _, o := range outcomes {
			rec.Resources = append(rec.Resources, o.Resource.ID)
			for k, v := range o.TagsToApply {
				if rec.TagsApplied == nil {
					rec.TagsApplied = map[string]string{}
				}
				rec.TagsApplied[k] = v
			}
		}
	}
	h.sink.Emit(ctx, rec)
}

func isThrottle(err error) bool {
	if err == nil {
		return false
	}
	// Code-string based classification so fakes and SDK errors match.
	msg := err.Error()
	for _, c := range []string{"Throttling", "Rate exceeded", "RequestLimitExceeded", "SlowDown", "TooManyRequests"} {
		if contains(msg, c) {
			return true
		}
	}
	return false
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func keysJSON(ts tagging.TagSet) string {
	b, err := json.Marshal(ts)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// --- dedup cache -----------------------------------------------------------

// DedupCache tracks recently seen event IDs with TTL eviction. It is safe
// for concurrent use.
type DedupCache struct {
	mu      sync.Mutex
	seen    map[string]time.Time
	ttl     time.Duration
	now     func() time.Time
	maxKeys int
}

// NewDedupCache creates a cache with the given TTL.
func NewDedupCache(ttl time.Duration) *DedupCache {
	return &DedupCache{seen: map[string]time.Time{}, ttl: ttl, now: time.Now, maxKeys: 10000}
}

// Seen reports whether the key was recorded within the TTL.
func (c *DedupCache) Seen(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.seen[key]
	if !ok {
		return false
	}
	if c.now().Sub(t) >= c.ttl {
		delete(c.seen, key)
		return false
	}
	return true
}

// CheckAndRecord atomically reports whether the key was already seen and,
// if not, records it. Exactly one concurrent caller gets first=true, which
// makes duplicate suppression deterministic under -race when SQS delivers
// the same event to multiple workers at once.
func (c *DedupCache) CheckAndRecord(key string) (first bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.seen[key]; ok && c.now().Sub(t) < c.ttl {
		return false
	}
	c.seen[key] = c.now()
	if len(c.seen) > c.maxKeys {
		now := c.now()
		for k, t := range c.seen {
			if now.Sub(t) >= c.ttl {
				delete(c.seen, k)
			}
		}
	}
	return true
}

// Record marks the key as seen.
func (c *DedupCache) Record(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen[key] = c.now()
	// Rough eviction to bound memory: if oversized, drop expired entries.
	if len(c.seen) > c.maxKeys {
		now := c.now()
		for k, t := range c.seen {
			if now.Sub(t) >= c.ttl {
				delete(c.seen, k)
			}
		}
	}
}

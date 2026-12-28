// Package handler implements the SQS-batch -> tag-compliance pipeline.
//
// Retry semantics (see README):
//   - Malformed messages, unsupported events, missing resources,
//     Auto Scaling managed instances, caller/role/policy refusals and
//     tag conflicts are permanent for this event: they are logged and
//     the message is NOT reported as a batch-item failure, so SQS
//     deletes it. Retrying would not change the outcome.
//   - Throttling, AWS service errors, unknown account->environment
//     mappings and context errors are reported as batch-item failures
//     via the Lambda partial-response feature, so only the failed
//     messages return to the queue. After the DLQ redrive policy's
//     maxReceiveCount they land in the DLQ for operator recovery.
//   - Tagging is idempotent: a resource whose tags already match is a
//     no-op, and duplicate deliveries of the same event are coalesced
//     with a per-invocation singleflight, so retries are safe.
package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/events"
	"github.com/example/tag-compliance/internal/tagging"
)

// ResourceRef identifies one created resource in a source account/region.
type ResourceRef struct {
	Service    string // "ec2", "ebs" or "rds"
	ResourceID string
	AccountID  string
	Region     string
}

// ResourceState is what Describe returns for a resource.
type ResourceState struct {
	Exists             bool
	Tags               map[string]string
	AutoScalingManaged bool
	ARN                string // RDS only; resolved lazily by the client on Apply
}

// TagClient abstracts the AWS tagging APIs so the handler is testable
// offline. The production implementation lives in internal/awsclient.
type TagClient interface {
	Describe(ctx context.Context, ref ResourceRef) (ResourceState, error)
	Apply(ctx context.Context, ref ResourceRef, tags map[string]string) error
}

// ClientFactory builds (or returns a cached) TagClient for an
// account/region. The production factory assumes the allowlisted role
// for cross-account targets.
type ClientFactory func(ctx context.Context, accountID, region string) (TagClient, error)

// SQSRecord mirrors one record of a Lambda SQS event.
type SQSRecord struct {
	MessageID string
	Body      string
}

// SQSEvent is a batch of SQS records.
type SQSEvent struct {
	Records []SQSRecord
}

// BatchItemFailure mirrors the Lambda partial-response item.
type BatchItemFailure struct {
	ItemIdentifier string
}

// Handler processes one SQS batch.
type Handler struct {
	cfg     config.Config
	factory ClientFactory
	logger  *slog.Logger
}

// New constructs a Handler. A nil logger uses slog.Default().
func New(cfg config.Config, factory ClientFactory, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{cfg: cfg, factory: factory, logger: logger}
}

// Handle processes ev with at most cfg.MaxConcurrency records in
// parallel, honouring ctx cancellation. It returns the batch-item
// failures (messages to keep in the queue) and a non-nil error only
// when the invocation itself cannot proceed (e.g. ctx cancelled
// before processing started).
func (h *Handler) Handle(ctx context.Context, ev SQSEvent) ([]BatchItemFailure, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.factory == nil {
		return nil, errors.New("handler: nil client factory")
	}
	conc := h.cfg.MaxConcurrency
	if conc < 1 {
		conc = 1
	}
	if conc > 5 {
		conc = 5
	}

	work := &batchWork{
		seen:    map[string]*resourceCall{},
		clients: map[string]TagClient{},
	}
	var (
		mu       sync.Mutex
		failures []BatchItemFailure
	)
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for _, rec := range ev.Records {
		wg.Add(1)
		go func(rec SQSRecord) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failures = append(failures, BatchItemFailure{ItemIdentifier: rec.MessageID})
				mu.Unlock()
				return
			}
			if h.processRecord(ctx, work, rec) {
				mu.Lock()
				failures = append(failures, BatchItemFailure{ItemIdentifier: rec.MessageID})
				mu.Unlock()
			}
		}(rec)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil && len(failures) == 0 {
		return nil, err
	}
	return failures, nil
}

// batchWork holds per-invocation, concurrency-safe state: the
// singleflight dedup table and the per-account/region client cache.
type batchWork struct {
	mu      sync.Mutex
	seen    map[string]*resourceCall
	clients map[string]TagClient
}

type resourceCall struct {
	done      chan struct{}
	transient bool
}

// processRecord returns true when the record must be reported as a
// batch-item failure (transient error). All other outcomes delete the
// message.
func (h *Handler) processRecord(ctx context.Context, work *batchWork, rec SQSRecord) bool {
	parsed, err := events.Parse([]byte(rec.Body))
	if err != nil {
		h.logger.Warn("malformed_event",
			"message_id", rec.MessageID, "error", err.Error())
		return false
	}
	if !parsed.Supported() {
		h.logger.Debug("unsupported_event_skipped",
			"message_id", rec.MessageID, "event_id", parsed.EventID,
			"event_name", parsed.EventName, "source", parsed.Source)
		return false
	}
	if parsed.Account == "" || parsed.Region == "" {
		h.logger.Warn("event_missing_account_or_region",
			"message_id", rec.MessageID, "event_id", parsed.EventID)
		return false
	}
	env, ok := h.cfg.EnvironmentFor(parsed.Account)
	if !ok {
		// No mapping: tagging with a guessed environment would be a
		// compliance error. Retry so a config fix can land; the DLQ
		// captures it if the mapping never appears.
		h.logger.Error("unknown_account_environment",
			"message_id", rec.MessageID, "event_id", parsed.EventID,
			"account", parsed.Account, "region", parsed.Region)
		return true
	}
	if !h.cfg.IsRegionAllowed(parsed.Region) {
		h.logger.Warn("region_not_allowlisted",
			"message_id", rec.MessageID, "event_id", parsed.EventID,
			"account", parsed.Account, "region", parsed.Region)
		return false
	}
	if !h.cfg.IsSameAccount(parsed.Account) {
		role, ok := h.cfg.RoleFor(parsed.Account)
		if !ok || role == "" {
			h.logger.Error("cross_account_role_not_allowlisted",
				"message_id", rec.MessageID, "event_id", parsed.EventID,
				"account", parsed.Account)
			return false
		}
	}
	if parsed.CreatedBy == "" {
		h.logger.Warn("caller_identity_missing",
			"message_id", rec.MessageID, "event_id", parsed.EventID,
			"account", parsed.Account, "region", parsed.Region)
		return false
	}
	if len(parsed.ResourceIDs) == 0 {
		h.logger.Warn("no_resource_ids_in_event",
			"message_id", rec.MessageID, "event_id", parsed.EventID,
			"event_name", parsed.EventName, "account", parsed.Account)
		return false
	}

	desired := tagging.DesiredTags(env, h.cfg.ManagedBy, parsed.CreatedBy)
	anyTransient := false
	for _, id := range parsed.ResourceIDs {
		if err := ctx.Err(); err != nil {
			return true
		}
		ref := ResourceRef{
			Service:    parsed.Service,
			ResourceID: id,
			AccountID:  parsed.Account,
			Region:     parsed.Region,
		}
		if h.processResource(ctx, work, rec.MessageID, parsed, ref, desired) {
			anyTransient = true
		}
	}
	return anyTransient
}

// processResource tags one resource, coalescing duplicate deliveries of
// the same event+resource within this invocation. Returns true on a
// transient failure.
func (h *Handler) processResource(ctx context.Context, work *batchWork, messageID string, parsed *events.ParsedEvent, ref ResourceRef, desired map[string]string) bool {
	key := parsed.EventID + "|" + ref.Service + "|" + ref.ResourceID
	work.mu.Lock()
	if call, ok := work.seen[key]; ok {
		work.mu.Unlock()
		// Duplicate of an in-flight or completed call: wait for the
		// first delivery and inherit its outcome.
		select {
		case <-call.done:
			return call.transient
		case <-ctx.Done():
			return true
		}
	}
	call := &resourceCall{done: make(chan struct{})}
	work.seen[key] = call
	work.mu.Unlock()

	call.transient = h.tagResource(ctx, work, messageID, parsed, ref, desired)
	close(call.done)
	return call.transient
}

func (h *Handler) tagResource(ctx context.Context, work *batchWork, messageID string, parsed *events.ParsedEvent, ref ResourceRef, desired map[string]string) bool {
	attrs := []any{
		"message_id", messageID,
		"event_id", parsed.EventID,
		"event_name", parsed.EventName,
		"account", ref.AccountID,
		"region", ref.Region,
		"service", ref.Service,
		"resource_id", ref.ResourceID,
		"dry_run", h.cfg.DryRun,
	}
	client, err := h.clientFor(ctx, work, ref)
	if err != nil {
		h.logger.Error("client_factory_failed", append(attrs, "error", err.Error())...)
		return true // transient: credentials/assume-role hiccups retry
	}
	state, err := client.Describe(ctx, ref)
	if err != nil {
		if isNotFound(err) {
			h.logger.Warn("resource_missing", append(attrs, "error", err.Error())...)
			return false
		}
		h.logger.Error("describe_failed", append(attrs, "error", err.Error())...)
		return true
	}
	if !state.Exists {
		h.logger.Warn("resource_missing", attrs...)
		return false
	}
	if ref.Service == events.ServiceEC2 && state.AutoScalingManaged {
		h.logger.Info("autoscaling_managed_skip", attrs...)
		return false
	}
	decision := tagging.Evaluate(state.Tags, desired)
	if len(decision.Conflicts) > 0 {
		for _, c := range decision.Conflicts {
			h.logger.Warn("tag_conflict_preserved",
				append(attrs, "tag", c.Key, "existing", c.Existing, "desired", c.Desired)...)
		}
	}
	if h.cfg.DryRun {
		if len(decision.ToApply) > 0 {
			h.logger.Info("dry_run_would_apply",
				append(attrs, "tags", decision.ToApply)...)
		} else if decision.AlreadyCompliant {
			h.logger.Debug("already_compliant", attrs...)
		} else {
			h.logger.Info("dry_run_conflicts_only", attrs...)
		}
		return false
	}
	if len(decision.ToApply) == 0 {
		if decision.AlreadyCompliant {
			h.logger.Debug("already_compliant", attrs...)
		}
		return false
	}
	if err := client.Apply(ctx, ref, decision.ToApply); err != nil {
		if isNotFound(err) {
			h.logger.Warn("resource_missing_on_apply", append(attrs, "error", err.Error())...)
			return false
		}
		h.logger.Error("apply_failed", append(attrs, "error", err.Error())...)
		return true
	}
	h.logger.Info("tags_applied", append(attrs, "tags", decision.ToApply)...)
	return false
}

// clientFor returns the cached TagClient for account|region, building it
// via the factory on first use. The cache is per Handle invocation.
func (h *Handler) clientFor(ctx context.Context, work *batchWork, ref ResourceRef) (TagClient, error) {
	key := ref.AccountID + "|" + ref.Region
	work.mu.Lock()
	if c, ok := work.clients[key]; ok {
		work.mu.Unlock()
		return c, nil
	}
	work.mu.Unlock()
	c, err := h.factory(ctx, ref.AccountID, ref.Region)
	if err != nil {
		return nil, err
	}
	work.mu.Lock()
	if existing, ok := work.clients[key]; ok {
		work.mu.Unlock()
		return existing, nil
	}
	work.clients[key] = c
	work.mu.Unlock()
	return c, nil
}

// isThrottling reports whether err looks like AWS throttling.
func isThrottling(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "throttl") ||
		strings.Contains(s, "requestlimitexceeded") ||
		strings.Contains(s, "toomanyrequests") ||
		strings.Contains(s, "rate exceeded") ||
		strings.Contains(s, "requesttimeout") ||
		strings.Contains(s, "serviceunavailable") ||
		strings.Contains(s, "internalerror") ||
		strings.Contains(s, "internal error")
}

// isNotFound reports whether err looks like "resource does not exist".
func isNotFound(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "notfound") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "doesnotexist") ||
		strings.Contains(s, "invalid") && strings.Contains(s, "not found")
}

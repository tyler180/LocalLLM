// Package processor implements the tag compliance engine: it turns a parsed
// CloudTrail event into tag decisions (apply / skip / conflict) against the
// configured policy, using injectable AWS interfaces so it is fully testable
// offline.
package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/aws"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/dedup"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/identity"
	"github.com/example/tag-compliance-pipeline/internal/tagging"
)

// Action is what the engine decided to do with a resource.
type Action string

const (
	// ActionApply means the resource is missing desired tags and they will be
	// (or were, outside dry-run) applied.
	ActionApply Action = "apply"
	// ActionSkip means the resource needs no changes or must not be touched
	// (e.g. Auto Scaling managed).
	ActionSkip Action = "skip"
	// ActionConflict means a desired tag exists with a different value; the
	// existing value is preserved and the conflict is reported.
	ActionConflict Action = "conflict"
)

// Decision is the engine's outcome for one resource.
type Decision struct {
	ResourceID string             `json:"resource_id"`
	Service    string             `json:"service"`
	Action     Action             `json:"action"`
	Reason     string             `json:"reason,omitempty"`
	ApplyTags  []aws.Tag          `json:"apply_tags,omitempty"`
	Conflicts  []tagging.Conflict `json:"conflicts,omitempty"`
}

// EventResult is the engine's outcome for one event.
type EventResult struct {
	EventID    string     `json:"event_id"`
	EventName  string     `json:"event_name"`
	Account    string     `json:"account"`
	Region     string     `json:"region"`
	CreatedBy  string     `json:"createdby"`
	Decision   Action     `json:"decision"`
	Resources  []Decision `json:"resources"`
	DryRun     bool       `json:"dry_run"`
	DurationMS int64      `json:"duration_ms"`
}

// Engine processes events against the configured policy.
type Engine struct {
	cfg    config.Config
	lister aws.Lister
	tagger aws.Tagger
	dedup  *dedup.Cache
	log    *slog.Logger
	maxRet int
	// backoff is the base delay for exponential retry of transient failures.
	backoff time.Duration

	// flightMu guards the flights map; flight refs are counted under it so
	// concurrent duplicates of the same event ID are serialized instead of
	// racing through the dedup check.
	flightMu sync.Mutex
	flights  map[string]*flight
}

// flight serializes processing of one event ID.
type flight struct {
	mu   sync.Mutex
	refs int
}

// Options tune the engine.
type Options struct {
	// MaxRetries for transient (throttle) API failures per resource. Default 3.
	MaxRetries int
	// Backoff base for exponential retry. Default 200ms.
	Backoff time.Duration
	// Logger for structured output. Defaults to slog default.
	Logger *slog.Logger
}

// New builds an Engine. lister discovers created resources; tagger applies
// tags. Both are interfaces so tests can inject fakes.
func New(cfg config.Config, lister aws.Lister, tagger aws.Tagger, cache *dedup.Cache, opts Options) *Engine {
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.Backoff <= 0 {
		opts.Backoff = 200 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Engine{
		cfg:     cfg,
		lister:  lister,
		tagger:  tagger,
		dedup:   cache,
		log:     opts.Logger,
		maxRet:  opts.MaxRetries,
		backoff: opts.Backoff,
		flights: map[string]*flight{},
	}
}

// acquire serializes processing of eventID. The returned function must be
// called exactly once when processing finishes.
func (e *Engine) acquire(eventID string) func() {
	if eventID == "" {
		return func() {}
	}
	e.flightMu.Lock()
	f, ok := e.flights[eventID]
	if !ok {
		f = &flight{}
		e.flights[eventID] = f
	}
	f.refs++
	e.flightMu.Unlock()

	f.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Unlock()
			e.flightMu.Lock()
			f.refs--
			if f.refs == 0 {
				delete(e.flights, eventID)
			}
			e.flightMu.Unlock()
		})
	}
}

// Handle processes one raw SQS message body (an EventBridge envelope). It
// returns the result and whether the message should be retried (true for
// transient failures only). Malformed messages are never retried.
func (e *Engine) Handle(ctx context.Context, body []byte) (EventResult, bool) {
	env, detail, err := events.Parse(body)
	if err != nil {
		e.log.Error("malformed event; dropping without retry", "error", err)
		return EventResult{Decision: ActionSkip, Resources: nil}, false
	}

	eventID := events.EventID(env, detail)
	account := events.ResolveAccount(env, detail)
	region := events.Region(env, detail)
	chain := identity.ChainOf(detail.UserIdentity)

	// CloudTrail events carrying errorCode describe failed API calls: no
	// resource was created, so there is nothing to tag. Consume quietly.
	if detail.ErrorCode != "" {
		e.log.Info("event reports an API error; nothing to tag",
			"event_id", eventID, "event_name", detail.EventName,
			"error_code", detail.ErrorCode, "error_message", detail.ErrorMessage)
		return EventResult{
			EventID:   eventID,
			EventName: detail.EventName,
			Account:   account,
			Region:    region,
			CreatedBy: chain.CreatedBy,
			DryRun:    e.cfg.DryRun,
			Decision:  ActionSkip,
			Resources: []Decision{{Reason: "API call failed: " + detail.ErrorCode}},
		}, false
	}

	result := EventResult{
		EventID:   eventID,
		EventName: detail.EventName,
		Account:   account,
		Region:    region,
		CreatedBy: chain.CreatedBy,
		DryRun:    e.cfg.DryRun,
	}

	// Serialize concurrent deliveries of the same event ID so the dedup
	// check-then-mark below is race-free.
	release := e.acquire(eventID)
	defer release()

	if account == "" || region == "" {
		e.log.Error("event missing account or region; dropping", "event_id", eventID, "account", account, "region", region)
		result.Decision = ActionSkip
		return result, false
	}

	envName, ok := e.cfg.EnvironmentFor(account)
	if !ok {
		e.log.Warn("account not mapped to an environment; skipping enforcement",
			"event_id", eventID, "account", account, "event_name", detail.EventName)
		result.Decision = ActionSkip
		result.Resources = []Decision{{Reason: "account not mapped to an environment"}}
		return result, false
	}

	if e.dedup != nil && e.dedup.Seen(eventID) {
		e.log.Info("duplicate event; skipping", "event_id", eventID, "event_name", detail.EventName)
		result.Decision = ActionSkip
		result.Resources = []Decision{{Reason: "duplicate delivery"}}
		return result, false
	}

	start := time.Now()
	var responseElements map[string]any
	if len(detail.ResponseElements) > 0 {
		if err := json.Unmarshal(detail.ResponseElements, &responseElements); err != nil {
			e.log.Error("malformed responseElements; dropping", "event_id", eventID, "error", err)
			result.Decision = ActionSkip
			return result, false
		}
	}

	desired := e.desiredTags(envName, chain.CreatedBy)

	refs, err := e.listWithRetry(ctx, account, region, detail.EventName, responseElements)
	if err != nil {
		retryable := aws.IsThrottle(err) || isTransient(err)
		e.log.Error("resource discovery failed",
			"event_id", eventID, "error", err, "retryable", retryable)
		result.Decision = ActionSkip
		result.Resources = []Decision{{Reason: "discovery failed: " + err.Error()}}
		result.DurationMS = time.Since(start).Milliseconds()
		return result, retryable
	}

	if len(refs) == 0 {
		e.log.Warn("no resources found for event; skipping (resource may have been deleted)",
			"event_id", eventID, "event_name", detail.EventName)
		result.Decision = ActionSkip
		result.Resources = []Decision{{Reason: "no resources found (possibly deleted)"}}
		result.DurationMS = time.Since(start).Milliseconds()
		return result, false
	}

	overall := ActionSkip
	var failed []string
	for _, ref := range refs {
		dec, err := e.processResource(ctx, ref, desired)
		if err != nil {
			if aws.IsThrottle(err) || isTransient(err) {
				failed = append(failed, ref.ID)
				e.log.Error("tagging failed with retryable error",
					"event_id", eventID, "resource", ref.ID, "error", err)
				continue
			}
			e.log.Error("tagging failed permanently; skipping resource",
				"event_id", eventID, "resource", ref.ID, "error", err)
			result.Resources = append(result.Resources, Decision{
				ResourceID: ref.ID, Service: ref.Service,
				Action: ActionSkip, Reason: "permanent error: " + err.Error(),
			})
			continue
		}
		result.Resources = append(result.Resources, dec)
		switch dec.Action {
		case ActionApply:
			overall = ActionApply
		case ActionConflict:
			if overall != ActionApply {
				overall = ActionConflict
			}
		}
	}
	result.Decision = overall

	if e.dedup != nil && len(failed) == 0 {
		e.dedup.Mark(eventID)
	}

	result.DurationMS = time.Since(start).Milliseconds()
	e.log.Info("event processed",
		"event_id", eventID,
		"event_name", detail.EventName,
		"account", account,
		"region", region,
		"createdby", chain.CreatedBy,
		"role_arn", chain.RoleARN,
		"issuer_arn", chain.IssuerARN,
		"decision", string(overall),
		"resources", len(result.Resources),
		"dry_run", e.cfg.DryRun,
		"duration_ms", result.DurationMS,
	)
	return result, len(failed) > 0
}

// desiredTags builds the tag set enforced on every resource.
func (e *Engine) desiredTags(environment, createdBy string) map[string]string {
	return map[string]string{
		"environment": environment,
		"managedby":   e.cfg.ManagedBy,
		"createdby":   createdBy,
	}
}

func (e *Engine) processResource(ctx context.Context, ref aws.ResourceRef, desired map[string]string) (Decision, error) {
	existing := tagsToMap(ref.Existing)

	if tagging.IsASGManaged(existing) {
		return Decision{
			ResourceID: ref.ID,
			Service:    ref.Service,
			Action:     ActionSkip,
			Reason:     "resource is managed by Auto Scaling group " + existing[tagging.ASGManagedTagKey],
		}, nil
	}

	plan := tagging.Plan(ref.ID, desired, existing)

	if len(plan.Conflicts) > 0 && len(plan.Add) == 0 {
		return Decision{
			ResourceID: ref.ID,
			Service:    ref.Service,
			Action:     ActionConflict,
			Reason:     "existing tag values differ from policy; preserved",
			Conflicts:  plan.Conflicts,
		}, nil
	}

	dec := Decision{
		ResourceID: ref.ID,
		Service:    ref.Service,
		Conflicts:  plan.Conflicts,
	}

	toApply := make([]aws.Tag, 0, len(plan.Add))
	for k, v := range plan.Add {
		toApply = append(toApply, aws.Tag{Key: k, Value: v})
	}
	sort.Slice(toApply, func(i, j int) bool { return toApply[i].Key < toApply[j].Key })

	if e.cfg.DryRun {
		dec.Action = ActionApply
		dec.Reason = "dry-run: tags would be applied"
		dec.ApplyTags = toApply
		if len(plan.Conflicts) > 0 {
			dec.Reason = "dry-run: tags would be applied; conflicts reported"
		}
		return dec, nil
	}

	if len(toApply) > 0 {
		if err := e.applyWithRetry(ctx, ref, toApply); err != nil {
			return dec, err
		}
	}

	switch {
	case len(toApply) > 0 && len(plan.Conflicts) > 0:
		dec.Action = ActionApply
		dec.Reason = "tags applied; conflicts preserved"
		dec.ApplyTags = toApply
	case len(toApply) > 0:
		dec.Action = ActionApply
		dec.Reason = "tags applied"
		dec.ApplyTags = toApply
	case len(plan.Conflicts) > 0:
		dec.Action = ActionConflict
		dec.Reason = "existing tag values differ from policy; preserved"
	default:
		dec.Action = ActionSkip
		dec.Reason = "already compliant"
	}
	return dec, nil
}

func (e *Engine) listWithRetry(ctx context.Context, account, region, eventName string, responseElements map[string]any) ([]aws.ResourceRef, error) {
	var lastErr error
	for attempt := 0; attempt <= e.maxRet; attempt++ {
		if attempt > 0 {
			if err := sleep(ctx, e.backoff<<uint(attempt-1)); err != nil {
				return nil, err
			}
		}
		refs, err := e.lister.ListCreatedResources(ctx, account, region, eventName, responseElements)
		if err == nil {
			return refs, nil
		}
		lastErr = err
		if !aws.IsThrottle(err) && !isTransient(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

func (e *Engine) applyWithRetry(ctx context.Context, ref aws.ResourceRef, tags []aws.Tag) error {
	var lastErr error
	for attempt := 0; attempt <= e.maxRet; attempt++ {
		if attempt > 0 {
			if err := sleep(ctx, e.backoff<<uint(attempt-1)); err != nil {
				return err
			}
		}
		err := e.tagger.ApplyTags(ctx, ref.Account, ref.Region, ref.Service, []string{ref.ID}, tags)
		if err == nil {
			return nil
		}
		lastErr = err
		if aws.IsNotFound(err) {
			return err
		}
		if !aws.IsThrottle(err) && !isTransient(err) {
			return err
		}
	}
	return lastErr
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func tagsToMap(tags []aws.Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[t.Key] = t.Value
	}
	return m
}

// isTransient recognizes common transient network/service errors that are
// worth retrying (kept string-based to avoid SDK-internal type coupling).
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"requesttimeout", "connection reset", "connection refused", "eof", "i/o timeout", "try again", "service unavailable", "internal server error", "500", "502", "503", "504"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// Summary renders an EventResult as a one-line structured log payload.
func Summary(r EventResult) string {
	parts := make([]string, 0, len(r.Resources))
	for _, d := range r.Resources {
		parts = append(parts, fmt.Sprintf("%s:%s", d.ResourceID, d.Action))
	}
	return fmt.Sprintf("event=%s name=%s account=%s region=%s createdby=%s decision=%s resources=[%s]",
		r.EventID, r.EventName, r.Account, r.Region, r.CreatedBy, r.Decision, strings.Join(parts, " "))
}

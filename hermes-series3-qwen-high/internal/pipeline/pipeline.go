// Package pipeline implements the tag compliance engine: it consumes SQS
// messages containing EventBridge-wrapped CloudTrail events, resolves the
// source account and region, enforces required tags on created resources,
// and reports partial batch failures.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"sync"
	"time"

	"tagcompliance/internal/awsclient"
	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/tags"
)

// ErrMalformed marks errors that will never succeed on redelivery (bad JSON,
// unsupported event types). They are still reported as batch failures so the
// message eventually lands on the DLQ after maxReceiveCount.
var ErrMalformed = errors.New("malformed message")

// SQSMessage is one SQS record handed to the pipeline.
type SQSMessage struct {
	MessageID string
	Body      string
}

// MessageOutcome records the processing result for a single message.
type MessageOutcome struct {
	MessageID   string
	ResourceIDs []string
	Applied     []tags.Tag
	Conflicts   []tags.Conflict
	Skipped     string // non-empty when the message was deliberately skipped
	Err         error
}

// BatchResult aggregates per-message outcomes for one SQS batch.
type BatchResult struct {
	Outcomes []MessageOutcome
}

// FailedIDs returns the message IDs that must be reported as batch item
// failures so SQS redelivers them (and eventually moves them to the DLQ).
func (b BatchResult) FailedIDs() []string {
	var ids []string
	for _, o := range b.Outcomes {
		if o.Err != nil {
			ids = append(ids, o.MessageID)
		}
	}
	return ids
}

// ClientFactory resolves per-account EC2/RDS clients for the event's region,
// assuming an allowlisted cross-account role when the event account differs
// from the pipeline account.
type ClientFactory interface {
	ClientsForAccount(ctx context.Context, accountID, region string) (awsclient.ClientBundle, error)
}

// Pipeline enforces tags on resources created by CloudTrail events.
type Pipeline struct {
	cfg     config.Config
	log     *slog.Logger
	factory ClientFactory

	// sem bounds in-flight message processing (concurrency limit).
	sem chan struct{}
}

// New builds a Pipeline. MaxConcurrency from cfg bounds parallel processing;
// the value is clamped to [1, 5] here regardless of configuration so a single
// batch never exceeds five concurrent workers.
func New(cfg config.Config, log *slog.Logger, factory ClientFactory) *Pipeline {
	limit := cfg.MaxConcurrency
	if limit < 1 {
		limit = 1
	}
	if limit > 5 {
		limit = 5
	}
	return &Pipeline{
		cfg:     cfg,
		log:     log,
		factory: factory,
		sem:     make(chan struct{}, limit),
	}
}

// ProcessBatch processes every message, at most MaxConcurrency at a time.
// It respects context cancellation: in-flight messages observe the cancel via
// their AWS calls, and messages not yet started are marked failed with
// context.Canceled so they are redelivered.
func (p *Pipeline) ProcessBatch(ctx context.Context, msgs []SQSMessage) BatchResult {
	var (
		mu       sync.Mutex
		outcomes []MessageOutcome
		wg       sync.WaitGroup
	)

	for _, msg := range msgs {
		if ctx.Err() != nil {
			// Cancellation: fail everything not yet started so SQS redelivers.
			mu.Lock()
			outcomes = append(outcomes, MessageOutcome{
				MessageID: msg.MessageID,
				Err:       ctx.Err(),
			})
			mu.Unlock()
			continue
		}

		// Acquire a concurrency slot (or fail fast if cancelled).
		select {
		case p.sem <- struct{}{}:
		case <-ctx.Done():
			mu.Lock()
			outcomes = append(outcomes, MessageOutcome{
				MessageID: msg.MessageID,
				Err:       ctx.Err(),
			})
			mu.Unlock()
			continue
		}

		wg.Add(1)
		go func(msg SQSMessage) {
			defer wg.Done()
			defer func() { <-p.sem }()
			outcome := p.processMessage(ctx, msg)
			mu.Lock()
			outcomes = append(outcomes, outcome)
			mu.Unlock()
		}(msg)
	}

	wg.Wait()
	return BatchResult{Outcomes: outcomes}
}

// processMessage handles one SQS message end to end.
func (p *Pipeline) processMessage(ctx context.Context, msg SQSMessage) MessageOutcome {
	out := MessageOutcome{MessageID: msg.MessageID}

	ev, err := events.Parse([]byte(msg.Body))
	if err != nil {
		p.log.Error("message parse failed",
			"message_id", msg.MessageID, "error", err, "error_class", "malformed")
		out.Err = fmt.Errorf("%w: %v", ErrMalformed, err)
		return out
	}
	out.ResourceIDs = ev.ResourceIDs

	// Failed API calls create nothing: skip without failing.
	if ev.APIError != "" {
		p.log.Info("skipping failed API call event",
			"message_id", msg.MessageID, "event_name", ev.EventName,
			"error_code", ev.APIError)
		out.Skipped = "api-error:" + ev.APIError
		return out
	}

	// Enforce environment from the configurable account mapping.
	environment, ok := p.cfg.EnvironmentFor(ev.AccountID)
	if !ok {
		p.log.Error("account not mapped to an environment",
			"message_id", msg.MessageID, "account_id", ev.AccountID,
			"event_name", ev.EventName, "error_class", "unmapped_account")
		out.Err = fmt.Errorf("account %s is not mapped to an environment", ev.AccountID)
		return out
	}

	// Skip Auto Scaling Group managed instances: their lifecycle (and tags)
	// are owned by the ASG.
	if ev.AutoScaling {
		p.log.Info("skipping autoscaling-managed resource",
			"message_id", msg.MessageID, "event_name", ev.EventName,
			"account_id", ev.AccountID, "region", ev.Region)
		out.Skipped = "autoscaling-managed"
		return out
	}

	// Resolve per-account clients (assumes the allowlisted role cross-account).
	bundle, err := p.factory.ClientsForAccount(ctx, ev.AccountID, ev.Region)
	if err != nil {
		p.log.Error("client resolution failed",
			"message_id", msg.MessageID, "account_id", ev.AccountID,
			"region", ev.Region, "error", err)
		out.Err = err
		return out
	}

	desired := tags.Desired(environment, p.cfg.ManagedBy, ev.CreatedBy)

	switch ev.EventName {
	case "RunInstances", "CreateVolume":
		err = p.enforceEC2(ctx, msg, bundle.EC2, ev, desired)
	case "CreateDBInstance":
		err = p.enforceRDS(ctx, msg, bundle.RDS, ev, desired)
	default:
		// Unreachable: events.Parse rejects unsupported names.
		err = fmt.Errorf("unsupported event name %q", ev.EventName)
	}
	if err != nil {
		p.log.Error("tag enforcement failed",
			"message_id", msg.MessageID, "event_name", ev.EventName,
			"account_id", ev.AccountID, "region", ev.Region, "error", err)
		out.Err = err
		return out
	}

	p.log.Info("message processed",
		"message_id", msg.MessageID, "event_name", ev.EventName,
		"account_id", ev.AccountID, "region", ev.Region,
		"resource_count", len(ev.ResourceIDs), "dry_run", p.cfg.DryRun)
	return out
}

// enforceEC2 describes existing tags for the created instances/volumes, diffs
// against desired tags and applies missing ones.
func (p *Pipeline) enforceEC2(ctx context.Context, msg SQSMessage, ec2api awsclient.EC2API, ev *events.Event, desired []tags.Tag) error {
	var (
		existing map[string]map[string]string
		err      error
	)

	describe := func() error {
		if ev.EventName == "RunInstances" {
			existing, err = ec2api.DescribeInstances(ctx, ev.ResourceIDs)
		} else {
			existing, err = ec2api.DescribeVolumes(ctx, ev.ResourceIDs)
		}
		return err
	}
	if err := retryThrottle(ctx, p.cfg, describe); err != nil {
		return err
	}

	for _, rid := range ev.ResourceIDs {
		tagsFor, ok := existing[rid]
		if !ok {
			// Missing resource: already deleted or never existed. Not fatal;
			// log and move on so the rest of the batch succeeds.
			p.log.Warn("resource not found, skipping",
				"message_id", msg.MessageID, "resource_id", rid,
				"account_id", ev.AccountID, "region", ev.Region)
			continue
		}

		plan := tags.Diff(desired, tagSlice(tagsFor))
		p.reportPlan(msg, ev, rid, plan)

		if len(plan.Add) == 0 {
			continue
		}
		if p.cfg.DryRun {
			p.log.Info("dry-run: would add tags",
				"message_id", msg.MessageID, "resource_id", rid,
				"tags", tagNames(plan.Add))
			continue
		}
		addMap := tagMap(plan.Add)
		if err := retryThrottle(ctx, p.cfg, func() error {
			return ec2api.CreateTags(ctx, rid, addMap)
		}); err != nil {
			return fmt.Errorf("tag resource %s: %w", rid, err)
		}
	}
	return nil
}

// enforceRDS describes existing tags for the created DB instance(s) and
// applies missing desired tags.
func (p *Pipeline) enforceRDS(ctx context.Context, msg SQSMessage, rdsapi awsclient.RDSAPI, ev *events.Event, desired []tags.Tag) error {
	var (
		existing map[string]map[string]string
		err      error
	)
	describe := func() error {
		existing, err = rdsapi.DescribeDBInstances(ctx, ev.ResourceIDs)
		return err
	}
	if err := retryThrottle(ctx, p.cfg, describe); err != nil {
		return err
	}

	for _, rid := range ev.ResourceIDs {
		tagsFor, ok := existing[rid]
		if !ok {
			p.log.Warn("resource not found, skipping",
				"message_id", msg.MessageID, "resource_id", rid,
				"account_id", ev.AccountID, "region", ev.Region)
			continue
		}

		plan := tags.Diff(desired, tagSlice(tagsFor))
		p.reportPlan(msg, ev, rid, plan)

		if len(plan.Add) == 0 {
			continue
		}
		if p.cfg.DryRun {
			p.log.Info("dry-run: would add tags",
				"message_id", msg.MessageID, "resource_id", rid,
				"tags", tagNames(plan.Add))
			continue
		}
		addMap := tagMap(plan.Add)
		if err := retryThrottle(ctx, p.cfg, func() error {
			return rdsapi.AddTags(ctx, rid, addMap)
		}); err != nil {
			return fmt.Errorf("tag resource %s: %w", rid, err)
		}
	}
	return nil
}

// reportPlan logs preserved keys and conflicts for one resource.
func (p *Pipeline) reportPlan(msg SQSMessage, ev *events.Event, resourceID string, plan tags.Plan) {
	if len(plan.Preserve) > 0 {
		p.log.Debug("preserving existing tags",
			"message_id", msg.MessageID, "resource_id", resourceID,
			"preserved", plan.Preserve)
	}
	for _, c := range plan.Conflicts {
		p.log.Warn("tag conflict detected, existing value preserved",
			"message_id", msg.MessageID, "resource_id", resourceID,
			"tag_key", c.Key, "existing_value", c.Existing,
			"desired_value", c.Desired, "event_name", ev.EventName,
			"account_id", ev.AccountID, "region", ev.Region)
	}
}

// retryThrottle runs fn, retrying only on AWS throttle errors with
// exponential backoff and full jitter. Non-throttle errors and context
// cancellation abort immediately.
func retryThrottle(ctx context.Context, cfg config.Config, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < cfg.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !awsclient.IsThrottle(lastErr) {
			return lastErr
		}
		if attempt == cfg.MaxRetries-1 {
			break
		}
		backoff := backoffWithJitter(cfg.RetryBaseDelay, attempt)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
	return fmt.Errorf("exhausted %d retries: %w", cfg.MaxRetries, lastErr)
}

// backoffWithJitter returns exponential backoff with full jitter, capped at
// 10s. attempt is zero-based.
func backoffWithJitter(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = 100 * time.Millisecond
	}
	max := float64(10 * time.Second)
	delay := float64(base) * math.Pow(2, float64(attempt))
	if delay > max {
		delay = max
	}
	return time.Duration(rand.Int63n(int64(delay)) + 1)
}

func tagSlice(m map[string]string) []tags.Tag {
	out := make([]tags.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, tags.Tag{Key: k, Value: v})
	}
	return out
}

func tagMap(ts []tags.Tag) map[string]string {
	m := make(map[string]string, len(ts))
	for _, t := range ts {
		m[t.Key] = t.Value
	}
	return m
}

func tagNames(ts []tags.Tag) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Key+"="+t.Value)
	}
	return out
}

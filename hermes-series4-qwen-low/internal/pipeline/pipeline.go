// Package pipeline processes SQS batches of EventBridge/CloudTrail events,
// enforcing tag policy on created resources with bounded concurrency,
// deduplication, retry with backoff, cancellation, and partial batch
// failure reporting.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	awslambdaevents "github.com/aws/aws-lambda-go/events"

	"tagcompliance/internal/awsapi"
	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/identity"
)

// Outcome classifies how a message was handled, for structured logging and
// batch item failure accounting.
type Outcome string

const (
	OutcomeTagged      Outcome = "tagged"      // tags applied (or planned in dry-run)
	OutcomeCompliant   Outcome = "compliant"   // resource already fully compliant
	OutcomeSkipped     Outcome = "skipped"     // ASG-managed or otherwise skipped
	OutcomeMalformed   Outcome = "malformed"   // unparseable; not retried
	OutcomeFailed      Outcome = "failed"      // transient failure; retried via SQS
	OutcomeDuplicate   Outcome = "duplicate"   // already processed in this process
	OutcomeUnsupported Outcome = "unsupported" // event type not handled; not retried
)

// Processor enforces tag policy across an SQS batch.
type Processor struct {
	cfg     config.Config
	factory awsapi.ClientFactory
	logger  *slog.Logger

	mu     sync.Mutex
	seen   map[string]time.Time // event key -> first-seen time
	lastGC time.Time
}

// NewProcessor builds a Processor. factory may be nil only in tests that
// never reach the AWS calls (not supported: pass a fake).
func NewProcessor(cfg config.Config, factory awsapi.ClientFactory, logger *slog.Logger) *Processor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Processor{
		cfg:     cfg,
		factory: factory,
		logger:  logger,
		seen:    map[string]time.Time{},
	}
}

// HandleBatch is the Lambda entrypoint. It returns an SQSEventResponse whose
// BatchItemFailures list contains the messageIds that should be retried;
// everything else is considered successfully processed by SQS.
func (p *Processor) HandleBatch(ctx context.Context, sqsEvent awslambdaevents.SQSEvent) (awslambdaevents.SQSEventResponse, error) {
	resp := awslambdaevents.SQSEventResponse{}
	if len(sqsEvent.Records) == 0 {
		return resp, nil
	}

	// Bound in-batch concurrency; the ESM also caps Lambda-level concurrency,
	// but a single batch must not fan out beyond MaxAllowedConcurrency either.
	workers := p.cfg.MaxConcurrency
	if workers > config.MaxAllowedConcurrency {
		workers = config.MaxAllowedConcurrency
	}
	if workers > len(sqsEvent.Records) {
		workers = len(sqsEvent.Records)
	}
	if workers < 1 {
		workers = 1
	}

	type result struct {
		messageID string
		failed    bool
	}
	results := make(chan result, len(sqsEvent.Records))

	jobs := make(chan awslambdaevents.SQSMessage)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for msg := range jobs {
				if ctx.Err() != nil {
					// Cancellation: report immediately for redelivery.
					results <- result{messageID: msg.MessageId, failed: true}
					continue
				}
				failed := p.processMessage(ctx, msg)
				results <- result{messageID: msg.MessageId, failed: failed}
			}
		}()
	}

	fed := 0
feed:
	for _, msg := range sqsEvent.Records {
		select {
		case <-ctx.Done():
			// Cancellation: stop feeding. Unfed messages are reported as
			// failures below so SQS redelivers them.
			break feed
		case jobs <- msg:
			fed++
		}
	}
	close(jobs)

	// Every fed message produces exactly one result (workers never block on
	// cancellation), so this loop terminates even when ctx is done.
	processed := map[string]bool{}
	for i := 0; i < fed; i++ {
		r := <-results
		processed[r.messageID] = true
		if r.failed {
			resp.BatchItemFailures = append(resp.BatchItemFailures,
				awslambdaevents.SQSBatchItemFailure{ItemIdentifier: r.messageID})
		}
	}
	wg.Wait()

	// Messages never fed due to cancellation are reported for redelivery.
	for _, msg := range sqsEvent.Records {
		if !processed[msg.MessageId] {
			resp.BatchItemFailures = append(resp.BatchItemFailures,
				awslambdaevents.SQSBatchItemFailure{ItemIdentifier: msg.MessageId})
		}
	}
	if ctx.Err() != nil {
		p.logger.Warn("batch cancelled; reporting unprocessed messages for redelivery",
			"error", ctx.Err(), "reported", len(resp.BatchItemFailures))
		return resp, ctx.Err()
	}

	p.logger.Info("batch processed",
		"records", len(sqsEvent.Records),
		"failures", len(resp.BatchItemFailures),
		"dry_run", p.cfg.DryRun,
	)
	return resp, nil
}

// processMessage handles one SQS message. It returns true if the message
// should be reported as a batch item failure (i.e. retried).
func (p *Processor) processMessage(ctx context.Context, msg awslambdaevents.SQSMessage) bool {
	body := []byte(msg.Body)

	ev, err := events.Parse(body)
	if err != nil {
		switch {
		case errors.Is(err, events.ErrMalformed):
			// Malformed messages will never become valid: drop them (no
			// retry) but log loudly so they can be investigated via DLQ-adjacent
			// tooling or log search.
			p.logger.Error("dropping malformed message",
				"message_id", msg.MessageId, "error", err)
			return false
		case errors.Is(err, events.ErrUnsupportedEvent):
			p.logger.Debug("skipping unsupported event",
				"message_id", msg.MessageId, "error", err)
			return false
		case errors.Is(err, events.ErrFailedAPICall):
			p.logger.Info("skipping failed API call event",
				"message_id", msg.MessageId, "error", err)
			return false
		default:
			p.logger.Error("unexpected parse error", "message_id", msg.MessageId, "error", err)
			return true
		}
	}

	// Deduplicate: SQS is at-least-once and EventBridge may redeliver. The
	// key is the EventBridge envelope id (unique per event) or, as a fallback,
	// the CloudTrail eventID plus resource IDs.
	key := ev.EnvelopeID
	if key == "" {
		key = ev.EventID + "|" + ev.EventName + "|" + ev.AccountID + "|" + ev.AWSRegion
		for _, r := range ev.Resources {
			key += "|" + string(r.Type) + ":" + r.ID
		}
	}
	if p.markSeen(key) {
		p.logger.Info("skipping duplicate event",
			"message_id", msg.MessageId, "event_key", key,
			"event_name", ev.EventName)
		return false
	}

	p.logger.Info("processing event",
		"message_id", msg.MessageId,
		"event_name", ev.EventName,
		"account_id", ev.AccountID,
		"region", ev.AWSRegion,
		"resources", len(ev.Resources),
		"dry_run", p.cfg.DryRun,
	)

	if err := p.enforce(ctx, ev); err != nil {
		if errors.Is(err, awsapi.ErrRoleNotAllowed) {
			// Permanent configuration error: retrying will not help, but we
			// still report failure so the message lands on the DLQ after
			// maxReceiveCount rather than being silently dropped.
			p.logger.Error("role not allowlisted; reporting failure for DLQ",
				"message_id", msg.MessageId, "error", err)
			return true
		}
		if awsapi.IsNotFound(err) {
			p.logger.Warn("resource not found (already deleted?); skipping",
				"message_id", msg.MessageId, "error", err)
			return false
		}
		p.logger.Error("enforcement failed",
			"message_id", msg.MessageId, "error", err)
		return true
	}
	return false
}

// markSeen records the key and reports whether it was already present.
// Expired entries are garbage collected opportunistically.
func (p *Processor) markSeen(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	if now.Sub(p.lastGC) > p.cfg.DedupTTL {
		for k, t := range p.seen {
			if now.Sub(t) > p.cfg.DedupTTL {
				delete(p.seen, k)
			}
		}
		p.lastGC = now
	}
	if _, dup := p.seen[key]; dup {
		return true
	}
	p.seen[key] = now
	return false
}

// enforcementError wraps a per-resource error with context.
type enforcementError struct {
	resource string
	err      error
}

func (e *enforcementError) Error() string {
	return fmt.Sprintf("resource %s: %v", e.resource, e.err)
}

func (e *enforcementError) Unwrap() error { return e.err }

// enforce applies tag policy to every resource in the event.
func (p *Processor) enforce(ctx context.Context, ev *events.Event) error {
	createdBy := identity.DerivedBy(ev.Caller)

	env, mapped := p.cfg.AccountEnvMap[ev.AccountID]
	if !mapped {
		// Unmapped account: we cannot enforce an environment tag. Log and
		// continue with the remaining required tags rather than failing the
		// whole message; operations should extend TAG_ACCOUNT_ENV_MAP.
		p.logger.Warn("account not in environment map; environment tag not enforced",
			"account_id", ev.AccountID, "event_name", ev.EventName)
	}

	for _, res := range ev.Resources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.enforceResource(ctx, ev, res, createdBy, env, mapped); err != nil {
			return &enforcementError{resource: string(res.Type) + "/" + res.ID, err: err}
		}
	}
	return nil
}

// asgManagedTag marks instances launched by an Auto Scaling group; those are
// managed by the ASG's launch template and must not be retagged by this
// pipeline.
const asgManagedTag = "aws:autoscaling:groupName"

func (p *Processor) enforceResource(ctx context.Context, ev *events.Event, res events.Resource, createdBy, env string, envMapped bool) error {
	desired := map[string]string{}
	if envMapped {
		desired["environment"] = env
	}
	desired["createdby"] = createdBy
	for _, req := range p.cfg.RequiredTags {
		if _, ok := desired[req]; !ok {
			if req == "managedby" && p.cfg.ManagedByValue != "" {
				desired[req] = p.cfg.ManagedByValue
			}
			// Other required tags without a derivable value are enforced only
			// if already present; missing ones are reported, never invented.
		}
	}

	switch res.Type {
	case events.ResourceInstance:
		return p.enforceEC2(ctx, ev, res, desired)
	case events.ResourceVolume:
		return p.enforceEC2(ctx, ev, res, desired)
	case events.ResourceDBInst:
		return p.enforceRDS(ctx, ev, res, desired)
	default:
		return fmt.Errorf("unknown resource type %q", res.Type)
	}
}

func (p *Processor) enforceEC2(ctx context.Context, ev *events.Event, res events.Resource, desired map[string]string) error {
	client, err := p.factory.EC2(ctx, ev.AccountID, ev.AWSRegion)
	if err != nil {
		return err
	}

	var existing []awsapi.TaggedResource
	switch res.Type {
	case events.ResourceInstance:
		existing, err = client.DescribeInstances(ctx, []string{res.ID})
	case events.ResourceVolume:
		existing, err = client.DescribeVolumes(ctx, []string{res.ID})
	}
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return fmt.Errorf("resource %s not found", res.ID)
	}
	tags := existing[0].Tags

	// Skip Auto Scaling managed instances.
	if res.Type == events.ResourceInstance {
		for _, t := range tags {
			if t.Key == asgManagedTag && t.Value != "" {
				p.logger.Info("skipping Auto Scaling managed instance",
					"resource_id", res.ID, "asg", t.Value)
				return nil
			}
		}
	}

	missing, conflicts := planTags(tags, desired)
	if len(missing) == 0 && len(conflicts) == 0 {
		p.logger.Info("resource compliant", "resource_id", res.ID, "outcome", string(OutcomeCompliant))
		return nil
	}
	for _, c := range conflicts {
		p.logger.Warn("tag conflict; existing value preserved",
			"resource_id", res.ID, "tag_key", c.Key,
			"existing", c.Existing, "desired", c.Desired)
	}
	if len(missing) == 0 {
		return nil
	}

	if p.cfg.DryRun {
		p.logger.Info("dry-run: would apply tags",
			"resource_id", res.ID, "tags", formatTags(missing))
		return nil
	}

	if err := p.withRetry(ctx, func() error {
		return client.CreateTags(ctx, []string{res.ID}, missing)
	}); err != nil {
		return err
	}
	p.logger.Info("tags applied", "resource_id", res.ID, "tags", formatTags(missing),
		"outcome", string(OutcomeTagged))
	return nil
}

func (p *Processor) enforceRDS(ctx context.Context, ev *events.Event, res events.Resource, desired map[string]string) error {
	client, err := p.factory.RDS(ctx, ev.AccountID, ev.AWSRegion)
	if err != nil {
		return err
	}

	existing, err := client.DescribeDBInstances(ctx, []string{res.ID})
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return fmt.Errorf("DB instance %s not found", res.ID)
	}
	tags := existing[0].Tags

	missing, conflicts := planTags(tags, desired)
	for _, c := range conflicts {
		p.logger.Warn("tag conflict; existing value preserved",
			"resource_id", res.ID, "tag_key", c.Key,
			"existing", c.Existing, "desired", c.Desired)
	}
	if len(missing) == 0 {
		if len(conflicts) == 0 {
			p.logger.Info("resource compliant", "resource_id", res.ID, "outcome", string(OutcomeCompliant))
		}
		return nil
	}

	if p.cfg.DryRun {
		p.logger.Info("dry-run: would apply tags",
			"resource_id", res.ID, "tags", formatTags(missing))
		return nil
	}

	// RDS tagging requires the resource ARN, which DescribeDBInstances
	// returns alongside the tags.
	arn := existing[0].ARN
	if arn == "" {
		return fmt.Errorf("no ARN returned for DB instance %s", res.ID)
	}
	if err := p.withRetry(ctx, func() error {
		return client.AddTagsToResource(ctx, arn, missing)
	}); err != nil {
		return err
	}
	p.logger.Info("tags applied", "resource_id", res.ID, "tags", formatTags(missing),
		"outcome", string(OutcomeTagged))
	return nil
}

// Conflict describes a tag that exists with a different value than desired.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// planTags computes missing tags (to add) and conflicts (existing values
// differ from desired). Existing values are always preserved: the pipeline
// never overwrites a tag that is already set.
func planTags(existing []awsapi.Tag, desired map[string]string) (missing []awsapi.Tag, conflicts []Conflict) {
	have := map[string]string{}
	for _, t := range existing {
		have[t.Key] = t.Value
	}
	for k, want := range desired {
		cur, ok := have[k]
		if !ok {
			missing = append(missing, awsapi.Tag{Key: k, Value: want})
			continue
		}
		if cur != want {
			conflicts = append(conflicts, Conflict{Key: k, Existing: cur, Desired: want})
		}
	}
	return missing, conflicts
}

// withRetry retries fn on throttling errors with exponential backoff plus
// jitter, respecting context cancellation.
func (p *Processor) withRetry(ctx context.Context, fn func() error) error {
	delay := p.cfg.RetryBaseDelay
	var err error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if !awsapi.IsThrottling(err) || attempt == p.cfg.MaxRetries {
			return err
		}
		// Exponential backoff with full jitter, capped at 20s.
		backoff := delay * (1 << uint(attempt))
		if backoff > 20*time.Second {
			backoff = 20 * time.Second
		}
		jitter := time.Duration(time.Now().UnixNano()%int64(backoff) + int64(backoff)/2)
		p.logger.Warn("throttled; retrying",
			"attempt", attempt+1, "max_retries", p.cfg.MaxRetries,
			"backoff", jitter.String(), "error", err)
		if serr := p.cfg.Sleep(ctx, jitter); serr != nil {
			return serr
		}
	}
	return err
}

func formatTags(tags []awsapi.Tag) string {
	parts := make([]string, 0, len(tags))
	for _, t := range tags {
		parts = append(parts, t.Key+"="+t.Value)
	}
	return strings.Join(parts, ",")
}

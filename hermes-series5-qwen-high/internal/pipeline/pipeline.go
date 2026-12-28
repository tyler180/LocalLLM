// Package pipeline implements the Lambda entrypoint: it consumes SQS
// messages (CloudTrail events delivered via EventBridge), enforces tag
// policy on the created resources, and reports partial batch failures back
// to SQS via ReportBatchItemFailures.
//
// Retry semantics (see README.md for the operator-facing version):
//
//   - Malformed or unsupported messages are logged at ERROR and ACKED
//     (dropped). Retrying cannot fix a malformed payload; operators inspect
//     them in structured logs.
//   - Transient failures (throttling, network errors, unclassified errors)
//     are returned as batch item failures: only those messages redrive after
//     the visibility timeout, up to maxReceiveCount, then land on the DLQ.
//   - Permanent failures (resource not found, access denied, conflicting
//     existing tags, unmapped accounts) are logged and ACKED; they never
//     burn redrive attempts.
//   - Duplicates are idempotent: within a batch, the same resource is
//     processed once (singleflight); across batches, a compliant resource
//     needs no API call because policy tags are already present.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/aws/aws-lambda-go/events"
	"github.com/example/tag-compliance-pipeline/internal/config"
	ctevents "github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/remediation"
	"github.com/example/tag-compliance-pipeline/internal/tags"
)

// TaggerProvider supplies per-account/region taggers. In production this is
// backed by remediation.ClientFactory; tests inject fakes.
type TaggerProvider interface {
	Tag(ctx context.Context, account, region string) (remediation.Tagger, error)
}

// Processor handles SQS batches. A Processor is safe for concurrent use.
type Processor struct {
	cfg  *config.Config
	log  *slog.Logger
	tags TaggerProvider
}

// New builds a Processor.
func New(cfg *config.Config, log *slog.Logger, provider TaggerProvider) *Processor {
	return &Processor{cfg: cfg, log: log, tags: provider}
}

// permanentMarker tags errors whose retry would be futile: they are logged
// and acknowledged instead of redriven to the DLQ.
type permanentMarker struct{ error }

func permanent(err error) error { return permanentMarker{err} }

func isPermanent(err error) bool {
	var pm permanentMarker
	return errors.As(err, &pm) ||
		errors.Is(err, ctevents.ErrMalformed) ||
		errors.Is(err, ctevents.ErrUnsupported) ||
		errors.Is(err, remediation.ErrNotFound) ||
		errors.Is(err, remediation.ErrAccessDenied)
}

// batchDedupe guarantees that concurrent duplicate deliveries of the same
// resource within one batch are processed exactly once. Instances are
// per-batch so state never leaks across invocations.
type batchDedupe struct {
	mu    sync.Mutex
	calls map[string]*call
}

type call struct {
	done chan struct{}
	err  error
}

func (d *batchDedupe) do(key string, fn func() error) error {
	d.mu.Lock()
	if c, ok := d.calls[key]; ok {
		d.mu.Unlock()
		<-c.done
		return c.err
	}
	c := &call{done: make(chan struct{})}
	d.calls[key] = c
	d.mu.Unlock()

	c.err = fn()
	close(c.done)
	return c.err
}

// HandleSQSEvent is the Lambda handler for SQS triggers with
// ReportBatchItemFailures enabled. Messages that fail transiently appear in
// BatchItemFailures; everything else is acknowledged.
func (p *Processor) HandleSQSEvent(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	resp := events.SQSEventResponse{}
	records := sqsEvent.Records
	if len(records) == 0 {
		return resp, nil
	}

	deduper := &batchDedupe{calls: map[string]*call{}}
	// Per-message outcome, keyed by MessageID: true = ack, false = fail.
	outcomes := sync.Map{} // string -> bool

	jobs := make(chan events.SQSMessage)
	workers := p.cfg.Concurrency
	if workers > len(records) {
		workers = len(records)
	}
	if workers < 1 {
		workers = 1
	}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for msg := range jobs {
				if ctx.Err() != nil {
					// Cancellation (Lambda shutdown / invocation timeout):
					// mark unprocessed; the message redrives on the next
					// invocation.
					outcomes.Store(msg.MessageId, false)
					continue
				}
				err := p.processMessage(ctx, deduper, msg)
				// Permanent errors are logged and acknowledged: redriving
				// cannot fix them and would only burn DLQ attempts.
				outcomes.Store(msg.MessageId, err == nil || isPermanent(err))
				if err != nil && !isPermanent(err) {
					p.log.Error("message processing failed; will redrive",
						"message_id", msg.MessageId,
						"error", err.Error(),
						"retryable", true)
				}
			}
		}()
	}

	for _, msg := range records {
		select {
		case jobs <- msg:
		case <-ctx.Done():
			// Stop dispatching; anything not yet handled stays un-stored in
			// outcomes and is reported as failed below.
			p.log.Warn("context cancelled; failing undispatched messages", "remaining_hint", len(records))
			goto drained
		}
	}
drained:
	close(jobs)
	wg.Wait()

	for _, msg := range records {
		if val, loaded := outcomes.Load(msg.MessageId); !loaded || val.(bool) != true {
			resp.BatchItemFailures = append(resp.BatchItemFailures,
				events.SQSBatchItemFailure{ItemIdentifier: msg.MessageId})
		}
	}
	p.log.Info("batch processed",
		"records", len(records),
		"failures", len(resp.BatchItemFailures),
		"dry_run", p.cfg.IsDryRun())
	return resp, nil
}

// processMessage handles one SQS message end to end.
func (p *Processor) processMessage(ctx context.Context, dedupe *batchDedupe, msg events.SQSMessage) error {
	body := []byte(msg.Body)
	evtList, err := ctevents.Parse(body)
	if err != nil {
		if errors.Is(err, ctevents.ErrMalformed) || errors.Is(err, ctevents.ErrUnsupported) {
			p.log.Error("skipping message: not retryable",
				"message_id", msg.MessageId,
				"reason", err.Error(),
				"body_prefix", prefix(string(body), 200))
			return permanent(err) // ACK: logged, not redriven
		}
		return err
	}

	var firstErr error
	var mu sync.Mutex
	for _, evt := range evtList {
		if err := p.processEvent(ctx, dedupe, evt); err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
		}
	}
	return firstErr
}

// processEvent enforces policy on every resource created by one CloudTrail
// event (RunInstances can carry many).
func (p *Processor) processEvent(ctx context.Context, dedupe *batchDedupe, evt ctevents.Event) error {
	env, ok := p.cfg.EnvironmentFor(evt.AccountID)
	if !ok {
		p.log.Error("account not mapped to an environment; acknowledging without tagging",
			"account", evt.AccountID, "event_id", evt.EventID,
			"event_name", evt.EventName)
		return permanent(fmt.Errorf("account %s has no environment mapping", evt.AccountID))
	}

	createdBy := deriveCreatedBy(evt)

	var firstErr error
	var mu sync.Mutex
	for _, res := range evt.Resources {
		res := res
		key := evt.AccountID + "|" + evt.AwsRegion + "|" + string(res.Type) + "|" + res.ID
		err := dedupe.do(key, func() error {
			return p.processResource(ctx, evt, res, env, createdBy)
		})
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
		}
	}
	return firstErr
}

// deriveCreatedBy resolves the caller identity for the createdby tag. For
// assumed roles the CloudTrail ARN already identifies role and session, e.g.
// arn:aws:sts::111122223333:assumed-role/TerraformLaunch/ec2-api.
func deriveCreatedBy(evt ctevents.Event) string {
	if evt.CallerARN != "" {
		return evt.CallerARN
	}
	if evt.CallerType != "" && evt.AccountID != "" {
		return fmt.Sprintf("%s:%s", evt.CallerType, evt.AccountID)
	}
	return "unknown"
}

func (p *Processor) processResource(ctx context.Context, evt ctevents.Event, res ctevents.ResourceID, env, createdBy string) error {
	tagger, err := p.tags.Tag(ctx, evt.AccountID, evt.AwsRegion)
	if err != nil {
		return err
	}

	ref := remediation.ResourceRef{
		Type:    res.Type,
		ID:      res.ID,
		ARN:     res.ARN,
		Region:  evt.AwsRegion,
		Account: evt.AccountID,
	}

	existing, err := tagger.GetTags(ctx, ref)
	if err != nil {
		if errors.Is(err, remediation.ErrNotFound) {
			p.log.Error("resource no longer exists; acknowledging",
				"resource_id", res.ID, "resource_type", string(res.Type),
				"account", evt.AccountID, "region", evt.AwsRegion)
			return permanent(err)
		}
		return err // throttling / transient: redrive
	}

	// Build the desired tag set from policy.
	desired := map[string]string{}
	for _, key := range p.cfg.RequiredTags {
		switch key {
		case "managedby":
			desired[key] = p.cfg.DefaultManagedBy
		case "createdby":
			desired[key] = createdBy
		case "environment":
			desired[key] = env
		}
	}
	// managedby and createdby are mandatory even if not listed.
	if _, ok := desired["managedby"]; !ok {
		desired["managedby"] = p.cfg.DefaultManagedBy
	}
	if _, ok := desired["createdby"]; !ok {
		desired["createdby"] = createdBy
	}

	plan := tags.Evaluate(tags.PlanOptions{
		Desired:    desired,
		Required:   p.cfg.RequiredTags,
		Existing:   existing,
		ASGManaged: tags.IsASGManaged(existing),
		DryRun:     p.cfg.IsDryRun(),
	})

	logAttrs := []any{
		"event_id", evt.EventID,
		"event_name", evt.EventName,
		"resource_id", res.ID,
		"resource_type", string(res.Type),
		"account", evt.AccountID,
		"region", evt.AwsRegion,
		"environment", env,
		"createdby", createdBy,
		"action", string(plan.Action),
	}

	switch plan.Action {
	case tags.ActionSkipASG:
		p.log.Info("skipping Auto Scaling managed resource", append(logAttrs, "reason", plan.Reason)...)
		return nil
	case tags.ActionSkipConflict:
		for _, c := range plan.Conflicts {
			p.log.Warn("tag conflict: existing tag preserved, policy value differs",
				append(logAttrs, "tag_key", c.Key, "existing_value", c.Existing, "desired_value", c.Desired)...)
		}
		return nil
	case tags.ActionSkipCompliant:
		p.log.Debug("resource already compliant", logAttrs...)
		return nil
	case tags.ActionDryRun:
		p.log.Info("dry-run: would tag resource", append(logAttrs, "tags", tagStrings(plan.Add))...)
		return nil
	case tags.ActionApply:
		if err := tagger.ApplyTags(ctx, ref, plan.Add); err != nil {
			return err
		}
		p.log.Info("applied required tags", append(logAttrs, "tags", tagStrings(plan.Add))...)
		return nil
	default:
		return fmt.Errorf("unknown plan action %q", plan.Action)
	}
}

func tagStrings(ts []tags.Tag) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.KV())
	}
	return out
}

func prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

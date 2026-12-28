// Package processor turns a batch of SQS records into tagging actions and
// reports per-item failures for Lambda partial batch responses.
//
// Semantics:
//   - Concurrency is bounded by a semaphore (default 5). Messages are
//     processed concurrently; resources within one event are tagged in
//     parallel only through the per-resource lock below, so concurrent
//     duplicate deliveries of the same resource serialize instead of
//     racing their Describe/Tag calls.
//   - Duplicate deliveries are de-duplicated by EventBridge event ID within
//     a Processor's lifetime, and made idempotent across invocations by the
//     preserve-existing-tags rule (a second delivery finds the tags already
//     present and makes no tagging call).
//   - Failed API calls (errorCode) and unsupported event types are skipped
//     terminally. Malformed messages, unknown accounts/roles, and
//     throttling/transient errors are item failures so SQS redelivers and
//     the DLQ eventually receives poison messages.
//   - Missing resources are terminal skips (see tagging.NotFoundError).
//   - Dry-run: no tagging API is ever called; would-be changes are logged.
package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/tagging"
)

// MaxConcurrency is the hard bound on simultaneous message handlers.
const MaxConcurrency = 5

// SQSEvent mirrors the subset of the SQS event source mapping payload the
// Lambda consumes.
type SQSEvent struct {
	Records []SQSRecord `json:"Records"`
}

// SQSRecord is one SQS message.
type SQSRecord struct {
	MessageID     string `json:"messageId"`
	ReceiptHandle string `json:"receiptHandle"`
	Body          string `json:"body"`
}

// BatchItemFailure is one entry of a Lambda partial batch response.
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

// PartialBatchResponse is returned to the Lambda runtime when any record
// failed; successful records are deleted from the queue, failed ones are
// retained for redelivery / DLQ.
type PartialBatchResponse struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}

// Result is the outcome of processing one record.
type Result struct {
	MessageID string
	Status    string // "tagged", "dry-run", "skipped", "duplicate", "conflict", "failed"
	Detail    string
}

// Processor is safe for concurrent use.
type Processor struct {
	cfg     config.Config
	factory tagging.Factory
	logger  *slog.Logger

	// seen guards against duplicate EventBridge event IDs in this process.
	mu       sync.Mutex
	seen     map[string]bool
	resLocks map[string]*sync.Mutex
	locksMu  sync.Mutex
	clientMu sync.Mutex
	ec2Cache map[string]tagging.EC2Client
	rdsCache map[string]tagging.RDSClient
}

// New builds a Processor. A nil logger falls back to slog.Default().
func New(cfg config.Config, factory tagging.Factory, logger *slog.Logger) *Processor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Processor{
		cfg:      cfg,
		factory:  factory,
		logger:   logger,
		seen:     map[string]bool{},
		resLocks: map[string]*sync.Mutex{},
		ec2Cache: map[string]tagging.EC2Client{},
		rdsCache: map[string]tagging.RDSClient{},
	}
}

// ProcessBatch processes all records with bounded concurrency and returns
// the results in input order. A record that fails returns an error for that
// record only; other records are unaffected.
func (p *Processor) ProcessBatch(ctx context.Context, ev SQSEvent) ([]Result, error) {
	results := make([]Result, len(ev.Records))
	sem := make(chan struct{}, MaxConcurrency)
	var wg sync.WaitGroup
	for i, rec := range ev.Records {
		// Respect cancellation before starting work.
		if err := ctx.Err(); err != nil {
			wg.Wait()
			return results[:i], err
		}
		wg.Add(1)
		go func(idx int, rec SQSRecord) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = Result{MessageID: rec.MessageID, Status: "failed", Detail: "context cancelled"}
				return
			}
			res, err := p.processOne(ctx, rec)
			if err != nil {
				res.Status = "failed"
				res.Detail = err.Error()
			}
			results[idx] = res
		}(i, rec)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, nil
}

// Failures converts results into a partial batch response: every record
// whose Status is "failed" is reported, all others are considered
// successfully processed (including skips, duplicates and conflicts).
func Failures(results []Result, records []SQSRecord) PartialBatchResponse {
	resp := PartialBatchResponse{BatchItemFailures: []BatchItemFailure{}}
	for _, r := range results {
		if r.Status == "failed" {
			resp.BatchItemFailures = append(resp.BatchItemFailures, BatchItemFailure{ItemIdentifier: r.MessageID})
		}
	}
	return resp
}

func (p *Processor) processOne(ctx context.Context, rec SQSRecord) (Result, error) {
	res := Result{MessageID: rec.MessageID}
	pe, err := events.Parse(rec.Body)
	if err != nil {
		// Malformed: report as a failure so it retries and eventually
		// reaches the DLQ for inspection instead of vanishing.
		p.logger.Warn("malformed message", "messageId", rec.MessageID, "error", err)
		return res, err
	}
	if pe.ID != "" {
		if !p.claim(pe.ID) {
			p.logger.Info("duplicate delivery skipped", "messageId", rec.MessageID, "eventId", pe.ID)
			res.Status = "duplicate"
			return res, nil
		}
	}
	if pe.Failed {
		p.logger.Info("skipping failed API call event", "messageId", rec.MessageID, "eventId", pe.ID,
			"eventName", pe.EventName, "eventSource", pe.EventSource)
		res.Status = "skipped"
		res.Detail = "api call failed"
		return res, nil
	}
	kind := events.KindOf(pe.EventSource, pe.EventName)
	if kind == events.KindUnknown {
		p.logger.Info("skipping unsupported event type", "messageId", rec.MessageID, "eventId", pe.ID,
			"eventName", pe.EventName, "eventSource", pe.EventSource)
		res.Status = "skipped"
		res.Detail = "unsupported event type"
		return res, nil
	}
	if len(pe.ResourceIDs) == 0 {
		p.logger.Info("no resource IDs in event", "messageId", rec.MessageID, "eventId", pe.ID, "eventName", pe.EventName)
		res.Status = "skipped"
		res.Detail = "no resource IDs"
		return res, nil
	}
	if pe.Caller == "" {
		return res, fmt.Errorf("cannot derive createdby from userIdentity")
	}
	env, ok := p.cfg.EnvironmentFor(pe.SourceAccount)
	if !ok {
		return res, fmt.Errorf("no environment mapping for source account %s", pe.SourceAccount)
	}
	if pe.SourceAccount != p.cfg.HandlerAccountID {
		if _, ok := p.cfg.RoleFor(pe.SourceAccount); !ok {
			return res, fmt.Errorf("no allowlisted cross-account role for source account %s", pe.SourceAccount)
		}
	}
	// One outcome for the whole event; a single resource failure fails the
	// item (partial failure reporting is per SQS record, not per resource).
	status := "tagged"
	if p.cfg.DryRun {
		status = "dry-run"
	}
	applied := false
	for _, id := range pe.ResourceIDs {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		out, err := p.tagResource(ctx, pe, kind, id, env)
		if err != nil {
			if tagging.IsNotFound(err) {
				p.logger.Warn("resource not found, skipping", "messageId", rec.MessageID,
					"eventId", pe.ID, "resource", id, "kind", kind, "error", err)
				continue
			}
			return res, err
		}
		switch out {
		case "conflict":
			status = "conflict"
			applied = true
		case "tagged", "dry-run":
			applied = true
		}
	}
	if !applied && status != "conflict" {
		// Every resource was missing, ASG-managed, or already fully tagged.
		status = "skipped"
	}
	res.Status = status
	return res, nil
}

// tagResource tags one resource, serialized per resource ID so concurrent
// duplicate deliveries cannot interleave Describe and Tag.
func (p *Processor) tagResource(ctx context.Context, pe *events.ParsedEvent, kind events.Kind, id, environment string) (string, error) {
	unlock := p.lockResource(pe.SourceAccount + "/" + pe.Region + "/" + string(kind) + "/" + id)
	defer unlock()

	switch kind {
	case events.KindEC2Instance:
		ec2, err := p.ec2For(ctx, pe.SourceAccount, pe.Region)
		if err != nil {
			return "", err
		}
		existing, err := ec2.DescribeInstances(ctx, []string{id})
		if err != nil {
			return "", err
		}
		tags, ok := existing[id]
		if !ok {
			return "", &tagging.NotFoundError{ResourceID: id, Err: errors.New("instance not returned by DescribeInstances")}
		}
		if tagging.IsAutoscalingManaged(tags) {
			p.logger.Info("skipping Auto Scaling managed instance", "instanceId", id,
				"eventId", pe.ID, "account", pe.SourceAccount, "region", pe.Region)
			return "skipped", nil
		}
		return p.apply(ctx, pe, kind, id, tags, environment, func(ctx context.Context, apply []tagging.Tag) error {
			return ec2.CreateInstanceTags(ctx, []string{id}, apply)
		})
	case events.KindEBSVolume:
		ec2, err := p.ec2For(ctx, pe.SourceAccount, pe.Region)
		if err != nil {
			return "", err
		}
		existing, err := ec2.DescribeVolumes(ctx, []string{id})
		if err != nil {
			return "", err
		}
		tags, ok := existing[id]
		if !ok {
			return "", &tagging.NotFoundError{ResourceID: id, Err: errors.New("volume not returned by DescribeVolumes")}
		}
		return p.apply(ctx, pe, kind, id, tags, environment, func(ctx context.Context, apply []tagging.Tag) error {
			return ec2.CreateVolumeTags(ctx, []string{id}, apply)
		})
	case events.KindRDSInstance:
		rds, err := p.rdsFor(ctx, pe.SourceAccount, pe.Region)
		if err != nil {
			return "", err
		}
		described, err := rds.DescribeDBInstances(ctx, []string{id})
		if err != nil {
			return "", err
		}
		res, ok := described[id]
		if !ok || res.ARN == "" {
			return "", &tagging.NotFoundError{ResourceID: id, Err: errors.New("db instance not returned by DescribeDBInstances")}
		}
		return p.apply(ctx, pe, kind, id, res.Tags, environment, func(ctx context.Context, apply []tagging.Tag) error {
			return rds.AddTagsToResource(ctx, res.ARN, apply)
		})
	default:
		return "", fmt.Errorf("unsupported kind %s", kind)
	}
}

func (p *Processor) apply(ctx context.Context, pe *events.ParsedEvent, kind events.Kind, id string, existing map[string]string, environment string, doTag func(context.Context, []tagging.Tag) error) (string, error) {
	apply, conflict := tagging.DesiredTags(existing, environment, p.cfg.ManagedBy, pe.Caller)
	if conflict != "" {
		p.logger.Warn("tag conflict, preserving existing value", "messageId", "", "eventId", pe.ID,
			"kind", kind, "resource", id, "account", pe.SourceAccount, "region", pe.Region, "conflict", conflict)
	}
	if len(apply) == 0 {
		p.logger.Info("resource already has required tags", "eventId", pe.ID, "kind", kind, "resource", id,
			"account", pe.SourceAccount, "region", pe.Region, "conflict", conflict)
		if conflict != "" {
			return "conflict", nil
		}
		return "skipped", nil
	}
	// Log the computed change in both modes; the decision is explicit.
	serialized, _ := json.Marshal(apply)
	if p.cfg.DryRun {
		p.logger.Info("dry-run: would tag resource", "eventId", pe.ID, "kind", kind, "resource", id,
			"account", pe.SourceAccount, "region", pe.Region, "wouldApply", string(serialized), "conflict", conflict)
		if conflict != "" {
			return "conflict", nil
		}
		return "dry-run", nil
	}
	if err := doTag(ctx, apply); err != nil {
		return "", err
	}
	p.logger.Info("tagged resource", "eventId", pe.ID, "kind", kind, "resource", id,
		"account", pe.SourceAccount, "region", pe.Region, "applied", string(serialized), "conflict", conflict)
	if conflict != "" {
		return "conflict", nil
	}
	return "tagged", nil
}

func (p *Processor) claim(eventID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen[eventID] {
		return false
	}
	p.seen[eventID] = true
	return true
}

func (p *Processor) lockResource(key string) func() {
	p.locksMu.Lock()
	m, ok := p.resLocks[key]
	if !ok {
		m = &sync.Mutex{}
		p.resLocks[key] = m
	}
	p.locksMu.Unlock()
	m.Lock()
	return m.Unlock
}

func (p *Processor) ec2For(ctx context.Context, account, region string) (tagging.EC2Client, error) {
	key := account + "/" + region
	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	if c, ok := p.ec2Cache[key]; ok {
		return c, nil
	}
	c, err := p.factory.EC2For(ctx, account, region)
	if err != nil {
		return nil, err
	}
	p.ec2Cache[key] = c
	return c, nil
}

func (p *Processor) rdsFor(ctx context.Context, account, region string) (tagging.RDSClient, error) {
	key := account + "/" + region
	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	if c, ok := p.rdsCache[key]; ok {
		return c, nil
	}
	c, err := p.factory.RDSFor(ctx, account, region)
	if err != nil {
		return nil, err
	}
	p.rdsCache[key] = c
	return c, nil
}

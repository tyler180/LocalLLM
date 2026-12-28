// Package processor turns SQS records carrying CloudTrail events into tag
// writes in the source account. It assumes a cross-account role per source
// account (allowlisted via config), computes desired tags, preserves
// existing valid tags, and reports per-record outcomes so the Lambda can
// return BatchItemFailures for partial batch failure reporting.
//
// Semantics:
//   - Dry-run (default) computes and logs planned writes only; no
//     CreateTags / TagResource calls are made.
//   - A record succeeds (and is deleted by the event source mapping) only
//     when every resource it names is tagged, already compliant, skipped
//     (Auto Scaling / dry-run CloudTrail event), or a dry-run plan.
//   - Any per-record error (malformed body, unallowlisted account,
//     missing resource after retries, throttling after retries, API
//     failure) is returned as a BatchItemFailure. The message is
//     redelivered by SQS and, after maxReceiveCount, lands in the DLQ for
//     operator inspection. Errors are never silently dropped.
//   - Processing is idempotent: duplicate CloudTrail event IDs within a
//     batch are processed once; re-delivery of an already-tagged resource
//     is a no-op because Diff finds nothing to write.
//   - Records run concurrently with a hard semaphore bound
//     (MaxConcurrency, default 5). Context cancellation stops new work
//     and aborts in-flight retries.
package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/eventparse"
	"github.com/example/tag-compliance/internal/tags"
)

// Record is one SQS record as delivered to the Lambda.
type Record struct {
	MessageID string
	Body      string
}

// BatchItemFailure mirrors the Lambda event-source-mapping response:
// one entry per message that must be retried.
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

// EC2Client reads and writes EC2 instance/volume tags in one account+region.
type EC2Client interface {
	// GetTags returns the current tags for an instance or volume.
	GetTags(ctx context.Context, resourceType, id string) (map[string]string, error)
	// CreateTags writes only the supplied tags (merge semantics of the API).
	CreateTags(ctx context.Context, resourceType string, ids []string, tagDiff map[string]string) error
}

// RDSClient reads and writes RDS instance tags in one account+region.
type RDSClient interface {
	// Describe returns the DB instance ARN and its current tags.
	Describe(ctx context.Context, identifier string) (arn string, current map[string]string, err error)
	// TagResource writes only the supplied tags.
	TagResource(ctx context.Context, arn string, tagDiff map[string]string) error
}

// AccountClients bundles the clients for one assumed-credentials session.
type AccountClients interface {
	EC2() EC2Client
	RDS() RDSClient
}

// ClientFactory creates clients for a source account by assuming the
// allowlisted role. Implementations cache assumed credentials.
type ClientFactory interface {
	ClientsFor(ctx context.Context, accountID, region string) (AccountClients, error)
}

// Processor is safe for concurrent use; one instance is shared across
// Lambda invocations in a warm container.
type Processor struct {
	cfg      config.Config
	factory  ClientFactory
	log      *slog.Logger
	sleep    func(ctx context.Context, d time.Duration) error
	now      func() time.Time
	rand     func() float64
	roleARNs map[string]string // resolved lazily via cfg; kept for clarity in errors
}

type Option func(*Processor)

func WithSleep(s func(ctx context.Context, d time.Duration) error) Option {
	return func(p *Processor) { p.sleep = s }
}
func WithRand(r func() float64) Option {
	return func(p *Processor) { p.rand = r }
}
func WithLogger(l *slog.Logger) Option {
	return func(p *Processor) {
		if l != nil {
			p.log = l
		}
	}
}

func New(cfg config.Config, factory ClientFactory, opts ...Option) *Processor {
	p := &Processor{
		cfg:     cfg,
		factory: factory,
		log:     slog.Default(),
		sleep:   sleepCtx,
		rand:    rand.Float64,
		now:     time.Now,
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ProcessBatch processes records with at most cfg.MaxConcurrency in
// flight, deduplicating by CloudTrail event ID. It returns the failures
// for the caller to embed in the Lambda response; a non-nil error is
// returned only when the batch itself cannot be processed (e.g. the
// context was cancelled before any work) — per-record errors never
// abort the batch.
func (p *Processor) ProcessBatch(ctx context.Context, records []Record) ([]BatchItemFailure, error) {
	if len(records) == 0 {
		return nil, nil
	}
	// Dedup by event ID: the first occurrence is processed; later
	// duplicates inherit its outcome.
	seen := map[string]int{} // eventID -> index of first record
	unique := make([]Record, 0, len(records))
	owner := make([]int, len(records)) // owner[i] = index into unique
	for i, r := range records {
		id := peekEventID(r.Body)
		if id != "" {
			if first, dup := seen[id]; dup {
				owner[i] = first
				continue
			}
			seen[id] = len(unique)
		}
		owner[i] = len(unique)
		unique = append(unique, r)
	}

	results := make([]error, len(unique))
	sem := make(chan struct{}, max(1, p.cfg.MaxConcurrency))
	var wg sync.WaitGroup
	for i := range unique {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := ctx.Err(); err != nil {
				results[i] = err
				return
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = ctx.Err()
				return
			}
			results[i] = p.processOne(ctx, unique[i])
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil && len(records) > 0 {
		// Cancellation is a batch-level signal: the event source mapping
		// should retry everything rather than delete partially done work.
		// Still report per-record failures below when work did run; if the
		// context died before any record started, return the error.
		if allUnstarted(results) {
			return nil, err
		}
	}
	failures := []BatchItemFailure{}
	for i, r := range records {
		if results[owner[i]] != nil {
			failures = append(failures, BatchItemFailure{ItemIdentifier: r.MessageID})
		}
	}
	return failures, nil
}

func allUnstarted(results []error) bool {
	for _, e := range results {
		if e == nil || !errors.Is(e, context.Canceled) && !errors.Is(e, context.DeadlineExceeded) {
			return false
		}
	}
	return true
}

func peekEventID(body string) string {
	var probe struct {
		Detail struct {
			EventID string `json:"eventID"`
		} `json:"detail"`
		EventID string `json:"eventID"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &probe); err != nil {
		return ""
	}
	if probe.Detail.EventID != "" {
		return probe.Detail.EventID
	}
	return probe.EventID
}

// processOne handles a single record; any error marks the record failed.
func (p *Processor) processOne(ctx context.Context, rec Record) error {
	ev, err := eventparse.Parse(rec.Body)
	if err != nil {
		p.log.Error("malformed message", "message_id", rec.MessageID, "error", err)
		return fmt.Errorf("parse: %w", err)
	}
	account := ev.SourceAccount()
	if account == "" {
		return fmt.Errorf("event %s/%s has no source account", ev.EventSource, ev.EventName)
	}
	env, ok := p.cfg.AccountEnv[account]
	if !ok {
		p.log.Error("source account not allowlisted", "message_id", rec.MessageID,
			"event_id", ev.EventID, "source_account", account, "region", ev.Region)
		return fmt.Errorf("account %s is not in the allowlisted account/env mapping", account)
	}
	if ev.Region == "" {
		return fmt.Errorf("event %s has no awsRegion", ev.EventID)
	}
	desired, err := tags.Desired(ev, env, p.cfg.ManagedBy)
	if err != nil {
		return err
	}
	switch {
	case ev.EventSource == "ec2.amazonaws.com" && ev.EventName == "RunInstances":
		return p.handleRunInstances(ctx, rec, ev, desired)
	case ev.EventSource == "ec2.amazonaws.com" && ev.EventName == "CreateVolume":
		return p.handleCreateVolume(ctx, rec, ev, desired)
	case ev.EventSource == "rds.amazonaws.com" && ev.EventName == "CreateDBInstance":
		return p.handleCreateDBInstance(ctx, rec, ev, desired)
	default:
		return fmt.Errorf("unsupported event %s/%s (event_id %s)", ev.EventSource, ev.EventName, ev.EventID)
	}
}

func (p *Processor) clients(ctx context.Context, ev *eventparse.Event) (AccountClients, error) {
	// Validate the allowlisted role before assuming anything.
	if _, err := p.cfg.RoleARNFor(ev.SourceAccount()); err != nil {
		return nil, err
	}
	return p.factory.ClientsFor(ctx, ev.SourceAccount(), ev.Region)
}

func (p *Processor) handleRunInstances(ctx context.Context, rec Record, ev *eventparse.Event, desired map[string]string) error {
	var req struct {
		DryRun bool `json:"dryRun"`
	}
	if err := ev.DecodeRequest(&req); err != nil {
		return err
	}
	if req.DryRun {
		p.log.Info("skipping dry-run CloudTrail event", "event_id", ev.EventID, "source_account", ev.SourceAccount())
		return nil
	}
	var resp struct {
		InstancesSet struct {
			Items []eventparse.InstanceItem `json:"items"`
		} `json:"instancesSet"`
	}
	if err := ev.DecodeResponse(&resp); err != nil {
		return err
	}
	if len(resp.InstancesSet.Items) == 0 {
		return fmt.Errorf("RunInstances event %s lists no instances", ev.EventID)
	}
	// Auto Scaling launches are owned by the ASG, not this pipeline.
	// If every instance is ASG-managed the record is a skip; if some are
	// ASG-managed only those are skipped and the rest are still tagged.
	work := make([]string, 0, len(resp.InstancesSet.Items))
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID == "" {
			return fmt.Errorf("RunInstances event %s has an instance item with no instanceId", ev.EventID)
		}
		if tags.HasASGTag(item.Tags) {
			p.log.Info("skipping Auto Scaling managed instance", "event_id", ev.EventID,
				"source_account", ev.SourceAccount(), "region", ev.Region,
				"resource_type", "instance", "resource_id", item.InstanceID)
			continue
		}
		work = append(work, item.InstanceID)
	}
	if len(work) == 0 {
		return nil
	}
	clients, err := p.clients(ctx, ev)
	if err != nil {
		return err
	}
	ec2 := clients.EC2()
	for _, id := range work {
		if err := p.tagEC2(ctx, rec, ev, desired, "instance", id, ec2); err != nil {
			return err
		}
	}
	return nil
}

func (p *Processor) handleCreateVolume(ctx context.Context, rec Record, ev *eventparse.Event, desired map[string]string) error {
	var resp struct {
		VolumeID string `json:"volumeId"`
	}
	if err := ev.DecodeResponse(&resp); err != nil {
		return err
	}
	if resp.VolumeID == "" {
		return fmt.Errorf("CreateVolume event %s has no volumeId", ev.EventID)
	}
	clients, err := p.clients(ctx, ev)
	if err != nil {
		return err
	}
	return p.tagEC2(ctx, rec, ev, desired, "volume", resp.VolumeID, clients.EC2())
}

func (p *Processor) handleCreateDBInstance(ctx context.Context, rec Record, ev *eventparse.Event, desired map[string]string) error {
	var resp struct {
		DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
	}
	if err := ev.DecodeResponse(&resp); err != nil {
		return err
	}
	if resp.DBInstanceIdentifier == "" {
		return fmt.Errorf("CreateDBInstance event %s has no dBInstanceIdentifier", ev.EventID)
	}
	clients, err := p.clients(ctx, ev)
	if err != nil {
		return err
	}
	rds := clients.RDS()
	var arn string
	var current map[string]string
	if err := p.retry(ctx, "rds.DescribeDBInstances", func() error {
		var derr error
		arn, current, derr = rds.Describe(ctx, resp.DBInstanceIdentifier)
		return derr
	}); err != nil {
		return err
	}
	add, conflicts := tags.Diff(desired, current)
	p.logEvent(rec, ev, "rds", resp.DBInstanceIdentifier, add, conflicts)
	if len(add) == 0 {
		return nil
	}
	if p.cfg.DryRun {
		p.log.Info("dry-run: would tag RDS instance", "event_id", ev.EventID, "message_id", rec.MessageID,
			"source_account", ev.SourceAccount(), "region", ev.Region, "resource_type", "db_instance",
			"resource_id", resp.DBInstanceIdentifier, "dry_run", true, "add", add)
		return nil
	}
	if err := p.retry(ctx, "rds.TagResource", func() error {
		return rds.TagResource(ctx, arn, add)
	}); err != nil {
		return err
	}
	p.log.Info("tagged RDS instance", "event_id", ev.EventID, "message_id", rec.MessageID,
		"source_account", ev.SourceAccount(), "region", ev.Region, "resource_type", "db_instance",
		"resource_id", resp.DBInstanceIdentifier, "dry_run", false, "add", add)
	return nil
}

func (p *Processor) tagEC2(ctx context.Context, rec Record, ev *eventparse.Event, desired map[string]string, resourceType, id string, ec2 EC2Client) error {
	var current map[string]string
	err := p.retry(ctx, "ec2.GetTags", func() error {
		var derr error
		current, derr = ec2.GetTags(ctx, resourceType, id)
		return derr
	})
	if err != nil {
		return err
	}
	add, conflicts := tags.Diff(desired, current)
	p.logEvent(rec, ev, resourceType, id, add, conflicts)
	if len(add) == 0 {
		return nil
	}
	if p.cfg.DryRun {
		p.log.Info("dry-run: would tag EC2 resource", "event_id", ev.EventID, "message_id", rec.MessageID,
			"source_account", ev.SourceAccount(), "region", ev.Region, "resource_type", resourceType,
			"resource_id", id, "dry_run", true, "add", add)
		return nil
	}
	if err := p.retry(ctx, "ec2.CreateTags", func() error {
		return ec2.CreateTags(ctx, resourceType, []string{id}, add)
	}); err != nil {
		return err
	}
	p.log.Info("tagged EC2 resource", "event_id", ev.EventID, "message_id", rec.MessageID,
		"source_account", ev.SourceAccount(), "region", ev.Region, "resource_type", resourceType,
		"resource_id", id, "dry_run", false, "add", add)
	return nil
}

func (p *Processor) logEvent(rec Record, ev *eventparse.Event, resourceType, id string, add map[string]string, conflicts []string) {
	for _, c := range conflicts {
		p.log.Warn("tag conflict preserved", "event_id", ev.EventID, "message_id", rec.MessageID,
			"source_account", ev.SourceAccount(), "region", ev.Region,
			"resource_type", resourceType, "resource_id", id, "conflict", c)
	}
	if len(add) == 0 {
		p.log.Info("resource already compliant", "event_id", ev.EventID, "message_id", rec.MessageID,
			"source_account", ev.SourceAccount(), "region", ev.Region,
			"resource_type", resourceType, "resource_id", id)
	}
}

// retry runs fn with exponential backoff + full jitter, only for errors
// classified as retryable (throttling, 5xx, timeouts, NotFound which may
// reflect eventual consistency right after resource creation). Attempts
// are bounded by cfg.MaxAttempts; context cancellation aborts the wait.
func (p *Processor) retry(ctx context.Context, op string, fn func() error) error {
	var lastErr error
	for attempt := 1; attempt <= p.cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !IsRetryable(lastErr) || attempt == p.cfg.MaxAttempts {
			break
		}
		delay := time.Duration(p.cfg.RetryBaseDelayMS) * time.Duration(1<<uint(attempt-1))
		delay = time.Duration(float64(delay) * (0.5 + p.rand()*0.5)) // full jitter in [0.5x, 1x)
		if err := p.sleep(ctx, delay); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s: %w", op, lastErr)
}

// IsRetryable classifies AWS-style errors. SDK v2 errors expose
// ErrorCode() via smithy.APIError; plain errors are inspected textually
// so fakes and wrapped errors classify consistently.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	code := errorCodeOf(err)
	switch code {
	case "Throttling", "ThrottlingException", "ThrottledException", "RequestLimitExceeded",
		"TooManyRequestsException", "ServiceUnavailable", "ServiceUnavailableException",
		"InternalError", "InternalFailure", "RequestTimeout", "RequestTimeoutException",
		// Resource may not be visible to Describe yet right after creation.
		"InvalidInstanceID.NotFound", "InvalidVolume.NotFound", "DBInstanceNotFound",
		"InvalidGroup.NotFound", "ResourceNotFoundException":
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"throttl", "too many requests", "requestlimitexceeded",
		"serviceunavailable", "service unavailable", "requesttimeout", "internalerror",
		"status code: 429", "status code: 503", "status code: 500", "connection reset"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func errorCodeOf(err error) string {
	var ce interface{ ErrorCode() string }
	if errors.As(err, &ce) {
		return ce.ErrorCode()
	}
	return ""
}

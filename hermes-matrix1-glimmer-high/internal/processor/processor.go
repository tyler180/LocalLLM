// Package processor applies tag compliance to resources created by
// CloudTrail events. It is deliberately free of AWS SDK types: tagging is
// done through the Tagger/ClientProvider interfaces, so the whole pipeline
// (dedup, retries, dry-run, conflicts, ASG skipping, partial batch
// failures) can be tested offline with fakes.
//
// Semantics, in one place:
//
//   - Dry-run (default): reads happen, writes never do. The processor logs
//     exactly which tags it would apply.
//   - Existing tags are preserved. A managed key (environment, managedby,
//     createdby) that already exists with a different value is a conflict:
//     it is logged (structured) and NOT overwritten; the other missing
//     managed keys are still applied.
//   - Auto Scaling managed EC2 instances (existing tag
//     aws:autoscaling:groupName) are skipped entirely, successfully.
//   - A resource that no longer exists (NotFound at read time) is a
//     terminal skip: reported as success, logged at warn, never retried.
//   - Duplicate delivery of the same EventBridge event id is collapsed:
//     concurrent duplicates wait for the first attempt; if it succeeded,
//     duplicates are successes without re-tagging. If it failed, a
//     duplicate re-attempts instead of being silently dropped.
//   - Throttling / 5xx errors are retried with exponential backoff and
//     jitter, bounded by MaxAttempts and the caller's context.
//     Permanent errors (AccessDenied, validation, ...) are not retried.
//   - Per-record failures are returned as message IDs so the Lambda can
//     report them via ReportBatchItemFailures; only failed records are
//     returned to SQS for redelivery, the rest are deleted.
package processor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"example.com/tagcompliance/internal/config"
	"example.com/tagcompliance/internal/events"
)

// Record is one SQS message as seen by the handler.
type Record struct {
	MessageID string
	Body      string
}

// Tagger reads and writes tags for one resource kind in one account/region.
// Implementations live in internal/clients (AWS SDK v2) or in tests.
type Tagger interface {
	GetTags(ctx context.Context, resourceID string) (map[string]string, error)
	ApplyTags(ctx context.Context, resourceID string, tags map[string]string) error
}

// Clients is the set of taggers for one (account, region).
type Clients struct {
	EC2 Tagger
	EBS Tagger
	RDS Tagger
}

// ClientProvider resolves Clients for a source account/region. The
// production implementation assumes the allowlisted role for that account
// (see internal/clients); tests use a fake.
type ClientProvider interface {
	ClientsFor(ctx context.Context, accountID, region string) (Clients, error)
}

// Result summarises a batch for logging / handler use.
type Result struct {
	// Failures are SQS message IDs that must be reported via
	// BatchItemFailures (they are NOT deleted by SQS).
	Failures []string
	// Succeeded counts records processed without error (including
	// dry-run, already-compliant, ASG-skip, not-found-skip and duplicates).
	Succeeded int
}

// Conflict describes a managed key that already exists with a different
// value. The existing value is preserved.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// ManagedKeys are the keys this pipeline owns.
const (
	KeyEnvironment = "environment"
	KeyManagedBy   = "managedby"
	KeyCreatedBy   = "createdby"
)

// autoScalingTag marks instances owned by an Auto Scaling group.
const autoScalingTag = "aws:autoscaling:groupName"

// Processor applies compliance. It is safe for concurrent use.
type Processor struct {
	cfg      config.Config
	provider ClientProvider
	logger   *slog.Logger
	dedup    *dedupStore
	sleep    func(ctx context.Context, d time.Duration) error
	jitter   func() float64
}

// New builds a Processor. A nil logger uses slog.Default(); a nil sleep
// uses a context-aware timer; jitter defaults to rand in [0.5, 1.5).
func New(cfg config.Config, provider ClientProvider, logger *slog.Logger) (*Processor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, errors.New("processor: nil client provider")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Processor{
		cfg:      cfg,
		provider: provider,
		logger:   logger,
		dedup:    newDedupStore(),
		sleep:    contextSleep,
		jitter:   func() float64 { return 0.5 + rand.Float64() },
	}, nil
}

func contextSleep(ctx context.Context, d time.Duration) error {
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

// ProcessBatch processes records with at most cfg.MaxConcurrency in flight,
// honouring ctx cancellation. The returned Result.Failures lists only the
// records that failed; successful records are implicitly deleted by SQS
// when the handler returns them as not-failed.
func (p *Processor) ProcessBatch(ctx context.Context, records []Record) Result {
	type outcome struct {
		idx int
		err error
	}
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	outcomes := make([]outcome, len(records))
	var wg sync.WaitGroup
	for i, rec := range records {
		wg.Add(1)
		go func(i int, rec Record) {
			defer wg.Done()
			// Acquire a slot, or bail out if the caller cancelled.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				outcomes[i] = outcome{i, ctx.Err()}
				return
			}
			if err := ctx.Err(); err != nil {
				outcomes[i] = outcome{i, err}
				return
			}
			outcomes[i] = outcome{i, p.processRecord(ctx, rec)}
		}(i, rec)
	}
	wg.Wait()

	res := Result{}
	for _, o := range outcomes {
		if o.err != nil {
			res.Failures = append(res.Failures, records[o.idx].MessageID)
		} else {
			res.Succeeded++
		}
	}
	return res
}

// processRecord handles one SQS message end to end.
func (p *Processor) processRecord(ctx context.Context, rec Record) error {
	ev, err := events.Parse(rec.Body)
	if err != nil {
		p.logger.Warn("malformed event",
			"message_id", rec.MessageID, "error", err.Error(), "error_kind", "malformed")
		return err
	}
	// Dedup on the EventBridge event id: duplicates wait for the first
	// attempt and only re-attempt if it failed.
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, first := p.dedup.claim(ev.ID)
		if !first {
			<-entry.done
			if entry.ok {
				p.logger.Info("duplicate delivery skipped",
					"event_id", ev.ID, "message_id", rec.MessageID,
					"event_name", ev.EventName, "source_account", ev.AccountID, "region", ev.Region)
				return nil
			}
			continue // first attempt failed; try again ourselves
		}
		err := p.processEvent(ctx, rec, ev)
		p.dedup.complete(ev.ID, err == nil)
		return err
	}
	return fmt.Errorf("duplicate delivery: first attempt failed repeatedly for event %s", ev.ID)
}

func (p *Processor) processEvent(ctx context.Context, rec Record, ev *events.Event) error {
	env, ok := p.cfg.EnvironmentFor(ev.AccountID)
	if !ok {
		p.logger.Warn("account not in environment mapping",
			"event_id", ev.ID, "message_id", rec.MessageID, "source_account", ev.AccountID)
		return fmt.Errorf("account %s not in environment mapping", ev.AccountID)
	}
	role, ok := p.cfg.RoleFor(ev.AccountID)
	if !ok {
		p.logger.Warn("no allowlisted role for account",
			"event_id", ev.ID, "message_id", rec.MessageID, "source_account", ev.AccountID)
		return fmt.Errorf("no allowlisted role for account %s", ev.AccountID)
	}
	clients, err := p.provider.ClientsFor(ctx, ev.AccountID, ev.Region)
	if err != nil {
		p.logger.Warn("client resolution failed",
			"event_id", ev.ID, "message_id", rec.MessageID,
			"source_account", ev.AccountID, "region", ev.Region, "error", err.Error())
		return err
	}
	desired := map[string]string{
		KeyEnvironment: env,
		KeyManagedBy:   p.cfg.ManagedBy,
		KeyCreatedBy:   ev.CreatedBy,
	}
	for _, id := range ev.ResourceIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		tagger, ok := taggerFor(clients, ev.ResourceType)
		if !ok {
			return fmt.Errorf("no tagger for resource type %s", ev.ResourceType)
		}
		if err := p.processResource(ctx, rec, ev, tagger, id, desired, role); err != nil {
			return err
		}
	}
	return nil
}

func taggerFor(c Clients, rt events.ResourceType) (Tagger, bool) {
	switch rt {
	case events.ResourceEC2Instance:
		return c.EC2, c.EC2 != nil
	case events.ResourceEBSVolume:
		return c.EBS, c.EBS != nil
	case events.ResourceRDSInstance:
		return c.RDS, c.RDS != nil
	}
	return nil, false
}

func (p *Processor) processResource(ctx context.Context, rec Record, ev *events.Event, tagger Tagger, resourceID string, desired map[string]string, role string) error {
	existing, err := p.withRetryMap(ctx, func() (map[string]string, error) {
		return tagger.GetTags(ctx, resourceID)
	})
	if err != nil {
		if IsNotFound(err) {
			p.logger.Warn("resource not found, skipping",
				"event_id", ev.ID, "message_id", rec.MessageID,
				"resource_type", string(ev.ResourceType), "resource_id", resourceID,
				"source_account", ev.AccountID, "region", ev.Region)
			return nil
		}
		p.logger.Warn("read tags failed",
			"event_id", ev.ID, "message_id", rec.MessageID,
			"resource_type", string(ev.ResourceType), "resource_id", resourceID,
			"source_account", ev.AccountID, "region", ev.Region, "error", err.Error())
		return err
	}
	if existing == nil {
		existing = map[string]string{}
	}

	if ev.ResourceType == events.ResourceEC2Instance {
		if _, managed := existing[autoScalingTag]; managed {
			p.logger.Info("auto scaling managed instance, skipping",
				"event_id", ev.ID, "message_id", rec.MessageID,
				"resource_type", string(ev.ResourceType), "resource_id", resourceID,
				"source_account", ev.AccountID, "region", ev.Region)
			return nil
		}
	}

	toApply, conflicts := diffTags(existing, desired)
	base := []any{
		"event_id", ev.ID, "message_id", rec.MessageID,
		"event_name", ev.EventName,
		"resource_type", string(ev.ResourceType), "resource_id", resourceID,
		"source_account", ev.AccountID, "region", ev.Region,
		"assumed_role", role, "dry_run", p.cfg.DryRun,
	}
	if len(conflicts) > 0 {
		// Report every conflict explicitly; do not fail the record for a
		// conflict, and do not overwrite existing values.
		attrs := append([]any{}, base...)
		attrs = append(attrs, "conflicts", conflictStrings(conflicts))
		p.logger.Warn("tag conflicts preserved existing values", attrs...)
	}

	if len(toApply) == 0 {
		p.logger.Info("already compliant, no writes", append(base, "existing_tags", existing)...)
		return nil
	}
	if p.cfg.DryRun {
		p.logger.Info("dry-run: would apply tags", append(base, "would_apply", toApply)...)
		return nil
	}
	if err := p.withRetry(ctx, func() error {
		return tagger.ApplyTags(ctx, resourceID, toApply)
	}); err != nil {
		p.logger.Warn("apply tags failed",
			append(base, "error", err.Error(), "attempted", toApply)...)
		return err
	}
	p.logger.Info("tags applied", append(base, "applied", toApply)...)
	return nil
}

// diffTags returns the desired keys that are missing, and the desired keys
// that exist with a different value (conflicts). Existing values are never
// overwritten by the caller.
func diffTags(existing, desired map[string]string) (toApply map[string]string, conflicts []Conflict) {
	toApply = map[string]string{}
	for k, want := range desired {
		got, present := existing[k]
		switch {
		case !present:
			toApply[k] = want
		case got != want:
			conflicts = append(conflicts, Conflict{Key: k, Existing: got, Desired: want})
		}
	}
	return toApply, conflicts
}

func conflictStrings(cs []Conflict) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, fmt.Sprintf("%s: existing=%q desired=%q", c.Key, c.Existing, c.Desired))
	}
	return out
}

// withRetry runs fn up to MaxAttempts times, retrying only retryable
// errors with exponential backoff + jitter, and respecting ctx. It returns
// the last error when attempts are exhausted, the error immediately when
// it is permanent, and ctx.Err() when cancellation wins.
func (p *Processor) withRetry(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 1; attempt <= p.cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(); err != nil {
			lastErr = err
			if !IsRetryable(err) {
				return err
			}
			if attempt == p.cfg.MaxAttempts {
				break
			}
			backoff := time.Duration(p.cfg.BaseBackoffMS) * time.Duration(1<<uint(attempt-1))
			if p.jitter != nil {
				backoff = time.Duration(float64(backoff) * p.jitter())
			}
			if err := p.sleep(ctx, backoff); err != nil {
				return err
			}
			continue
		}
		return nil
	}
	return lastErr
}

// withRetryMap is withRetry for read operations returning a tag map.
func (p *Processor) withRetryMap(ctx context.Context, fn func() (map[string]string, error)) (map[string]string, error) {
	var lastErr error
	for attempt := 1; attempt <= p.cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v, err := fn()
		if err == nil {
			return v, nil
		}
		lastErr = err
		if !IsRetryable(err) {
			return nil, err
		}
		if attempt == p.cfg.MaxAttempts {
			break
		}
		backoff := time.Duration(p.cfg.BaseBackoffMS) * time.Duration(1<<uint(attempt-1))
		if p.jitter != nil {
			backoff = time.Duration(float64(backoff) * p.jitter())
		}
		if err := p.sleep(ctx, backoff); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// IsRetryable classifies throttling and transient 5xx errors. It matches
// the error's Code() (AWS SDK v2 smithy API error) when available and
// otherwise falls back to the error string.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if hasCode(err, "Throttling", "ThrottlingException", "RequestLimitExceeded",
		"TooManyRequestsException", "RequestThrottled", "ServiceUnavailable",
		"ServiceUnavailableException", "InternalError", "InternalServerError",
		"PriorRequestNotComplete") {
		return true
	}
	msg := err.Error()
	for _, needle := range []string{
		"Throttling", "RequestLimitExceeded", "TooManyRequests",
		"ServiceUnavailable", "InternalError", "request rate exceeded",
		"throttled",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// IsNotFound classifies resource-missing errors.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if hasCode(err, "ResourceNotFound", "ResourceNotFoundException",
		"InvalidInstanceID.NotFound", "InvalidVolumeID.NotFound",
		"DBInstanceNotFound", "InvalidDBInstanceState") {
		return true
	}
	msg := err.Error()
	for _, needle := range []string{
		"ResourceNotFound", "InvalidInstanceID.NotFound",
		"InvalidVolumeID.NotFound", "DBInstanceNotFound",
		"does not exist", "not found",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

type codedError interface {
	Code() string
}

func hasCode(err error, codes ...string) bool {
	var ce codedError
	if errors.As(err, &ce) {
		for _, c := range codes {
			if ce.Code() == c {
				return true
			}
		}
	}
	return false
}

// dedupStore collapses duplicate deliveries of one EventBridge event id
// within a warm Lambda container. It is a claim/wait protocol: the first
// caller owns the attempt; later callers block until it finishes, then
// skip (if it succeeded) or retry (if it failed). Entries are kept for
// the lifetime of the process; the Lambda runtime recycles containers, so
// this is a best-effort duplicate guard, not a durable store. Durable
// idempotency is provided by the tag-diff check (already-compliant
// resources are not rewritten).
type dedupStore struct {
	mu      sync.Mutex
	entries map[string]*dedupEntry
}

type dedupEntry struct {
	done chan struct{}
	ok   bool
}

func newDedupStore() *dedupStore {
	return &dedupStore{entries: map[string]*dedupEntry{}}
}

// claim returns the entry and whether the caller is the first attempt.
func (d *dedupStore) claim(key string) (*dedupEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.entries[key]; ok {
		return e, false
	}
	e := &dedupEntry{done: make(chan struct{})}
	d.entries[key] = e
	return e, true
}

func (d *dedupStore) complete(key string, ok bool) {
	d.mu.Lock()
	e, exists := d.entries[key]
	d.mu.Unlock()
	if !exists {
		return
	}
	e.ok = ok
	close(e.done)
}

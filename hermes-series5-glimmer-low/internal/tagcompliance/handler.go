package tagcompliance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// TagClient reads and writes tags for one resource in a source account.
// Implementations must return ErrNotFound for deleted/missing resources.
type TagClient interface {
	GetTags(ctx context.Context, account, region, kind, resourceID string) (map[string]string, error)
	PutTags(ctx context.Context, account, region, kind, resourceID string, tags map[string]string) error
}

// IsThrottling reports whether err looks like a retryable AWS throttle.
func IsThrottling(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "throttl") || strings.Contains(msg, "requestlimitexceeded") ||
		strings.Contains(msg, "toomanyrequests") || strings.Contains(msg, "serviceunavailable")
}

var ErrNotFound = errors.New("resource not found")

// Processor enforces tags. Concurrency is bounded by Semaphore; duplicate
// event IDs are processed once per Processor instance (per invocation
// scope in Lambda, and coalesced within a batch).
type Processor struct {
	cfg    Config
	client TagClient
	sem    chan struct{}
	seenMu sync.Mutex
	seen   map[string]bool
	logger *slog.Logger
	rand   *rand.Rand
	randMu sync.Mutex
}

func NewProcessor(cfg Config, client TagClient, logger *slog.Logger) *Processor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Processor{cfg: cfg, client: client, sem: make(chan struct{}, 5), seen: map[string]bool{}, logger: logger, rand: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

// ProcessBatch returns the IDs of messages that failed, for use as
// Lambda batchItemFailures (partial failure reporting). A batch-level
// context cancellation aborts in-flight work and reports every
// unprocessed message as failed.
func (p *Processor) ProcessBatch(ctx context.Context, msgs []events.SQSMessage) []string {
	type result struct {
		id string
		ok bool
	}
	results := make(chan result, len(msgs))
	var wg sync.WaitGroup
	for _, m := range msgs {
		wg.Add(1)
		go func(m events.SQSMessage) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				results <- result{m.MessageId, false}
				return
			case p.sem <- struct{}{}:
			}
			defer func() { <-p.sem }()
			results <- result{m.MessageId, p.processOne(ctx, m)}
		}(m)
	}
	go func() { wg.Wait(); close(results) }()
	var failed []string
	for r := range results {
		if !r.ok {
			failed = append(failed, r.id)
		}
	}
	sort.Strings(failed)
	return failed
}

func (p *Processor) processOne(ctx context.Context, m events.SQSMessage) bool {
	ev, err := ParseEvent(m.Body)
	if err != nil {
		p.logger.Warn("parse failed", "message_id", m.MessageId, "error", err.Error())
		return false
	}
	// Duplicate delivery within this invocation: first wins.
	p.seenMu.Lock()
	if p.seen[ev.ID] {
		p.seenMu.Unlock()
		p.logger.Info("duplicate event skipped", "event_id", ev.ID, "message_id", m.MessageId)
		return true
	}
	p.seen[ev.ID] = true
	p.seenMu.Unlock()

	env, ok := p.cfg.AccountEnvironments[ev.AccountID]
	if !ok {
		p.logger.Warn("account not in environment mapping", "event_id", ev.ID, "account", ev.AccountID)
		return false
	}
	if _, ok := p.cfg.Roles[ev.AccountID]; !ok {
		p.logger.Warn("no allowlisted role for account", "event_id", ev.ID, "account", ev.AccountID)
		return false
	}
	desired := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   ev.Caller,
	}
	for _, resourceID := range ev.ResourceIDs {
		if !p.enforceOne(ctx, ev, resourceID, desired) {
			return false
		}
	}
	return true
}

func (p *Processor) enforceOne(ctx context.Context, ev Event, resourceID string, desired map[string]string) bool {
	existing, err := p.withRetry(ctx, func() (map[string]string, error) {
		return p.client.GetTags(ctx, ev.AccountID, ev.Region, ev.ResourceKind, resourceID)
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			p.logger.Info("resource missing, skipping", "event_id", ev.ID, "resource", resourceID, "kind", ev.ResourceKind)
			return true // permanent: retrying will not resurrect it
		}
		p.logger.Warn("GetTags failed", "event_id", ev.ID, "resource", resourceID, "error", err.Error())
		return false
	}
	// Auto Scaling managed instances: tag aws:autoscaling:groupName present.
	if ev.ResourceKind == "instance" {
		if _, ok := existing["aws:autoscaling:groupName"]; ok {
			p.logger.Info("auto scaling managed instance skipped", "event_id", ev.ID, "resource", resourceID)
			return true
		}
	}
	// Conflict detection: existing non-empty values for managed keys that
	// differ from desired. Preserve existing tags; report, do not overwrite.
	var conflicts []string
	toAdd := map[string]string{}
	for k, want := range desired {
		if got, present := existing[k]; present && got != "" && got != want {
			conflicts = append(conflicts, fmt.Sprintf("%s: existing=%q desired=%q", k, got, want))
		} else if !present || got == "" {
			toAdd[k] = want
		}
	}
	if len(conflicts) > 0 {
		p.logger.Warn("tag conflict, not overwriting", "event_id", ev.ID, "resource", resourceID, "conflicts", strings.Join(conflicts, "; "))
		return false
	}
	if len(toAdd) == 0 {
		p.logger.Info("already compliant", "event_id", ev.ID, "resource", resourceID)
		return true
	}
	if p.cfg.DryRun {
		p.logger.Info("dry-run would add tags", "event_id", ev.ID, "resource", resourceID, "kind", ev.ResourceKind, "account", ev.AccountID, "region", ev.Region, "tags", toAdd)
		return true
	}
	if err := p.withRetryVoid(ctx, func() error {
		return p.client.PutTags(ctx, ev.AccountID, ev.Region, ev.ResourceKind, resourceID, toAdd)
	}); err != nil {
		p.logger.Warn("PutTags failed", "event_id", ev.ID, "resource", resourceID, "error", err.Error())
		return false
	}
	p.logger.Info("tags applied", "event_id", ev.ID, "resource", resourceID, "tags", toAdd)
	return true
}

// withRetry retries throttling errors only, exponential backoff + jitter,
// bounded by cfg.MaxAttempts and ctx cancellation.
func (p *Processor) withRetry(ctx context.Context, fn func() (map[string]string, error)) (map[string]string, error) {
	var last error
	for attempt := 1; attempt <= p.cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := fn()
		if err == nil || !IsThrottling(err) || attempt == p.cfg.MaxAttempts {
			return out, err
		}
		last = err
		if !p.sleep(ctx, backoff(attempt, p.rand)) {
			return nil, ctx.Err()
		}
	}
	return nil, last
}

func (p *Processor) withRetryVoid(ctx context.Context, fn func() error) error {
	var last error
	for attempt := 1; attempt <= p.cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(); err == nil || !IsThrottling(err) || attempt == p.cfg.MaxAttempts {
			return err
		} else {
			last = err
		}
		if !p.sleep(ctx, backoff(attempt, p.rand)) {
			return ctx.Err()
		}
	}
	return last
}

func backoff(attempt int, r *rand.Rand) time.Duration {
	base := time.Duration(100<<uint(attempt-1)) * time.Millisecond
	return base + time.Duration(r.Int63n(int64(base/2)+1))
}

func (p *Processor) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

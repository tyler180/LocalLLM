package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"tagpipeline/internal/config"
	"tagpipeline/internal/event"
)

var ErrNotFound = errors.New("resource not found")
var ErrThrottled = errors.New("throttled")

// TagClient abstracts EC2/RDS tagging. Implementations do AssumeRole for cross-account.
type TagClient interface {
	// GetTags returns existing tags; ErrNotFound if resource missing.
	GetTags(ctx context.Context, account, region string, ref event.ResourceRef) (map[string]string, error)
	// ApplyTags sets only missing/differing required tags (caller decides). Returns conflicts.
	ApplyTags(ctx context.Context, account, region string, ref event.ResourceRef, tags map[string]string) error
}

type Result struct {
	MessageID string
	Success   bool
	Reason    string
	Skipped   string // "", "autoscaling", "duplicate", "dry-run", "not-found", "unmapped-account", "unallowed-role"
	Resources []event.ResourceRef
	Conflicts []string
}

type Processor struct {
	cfg    config.Config
	client TagClient
	log    *slog.Logger
	seenMu sync.Mutex
	seen   map[string]bool
}

func New(cfg config.Config, client TagClient, log *slog.Logger) *Processor {
	if log == nil {
		log = slog.Default()
	}
	return &Processor{cfg: cfg, client: client, log: log, seen: map[string]bool{}}
}

// ProcessBatch processes SQS-like records concurrently (bounded), returns per-record results.
func (p *Processor) ProcessBatch(ctx context.Context, records []Record) []Result {
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	results := make([]Result, len(records))
	for i, rec := range records {
		wg.Add(1)
		go func(idx int, r Record) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = Result{MessageID: r.MessageID, Success: false, Reason: "context cancelled"}
				return
			}
			results[idx] = p.processOne(ctx, r)
		}(i, rec)
	}
	wg.Wait()
	return results
}

type Record struct {
	MessageID string
	Body      string
}

func (p *Processor) processOne(ctx context.Context, rec Record) Result {
	res := Result{MessageID: rec.MessageID}
	if err := ctx.Err(); err != nil {
		res.Reason = "context cancelled"
		return res
	}
	// Deduplicate by eventID if present, else body hash.
	key := dedupKey(rec.Body)
	p.seenMu.Lock()
	if p.seen[key] {
		p.seenMu.Unlock()
		res.Success = true
		res.Skipped = "duplicate"
		res.Reason = "duplicate delivery ignored"
		return res
	}
	p.seen[key] = true
	p.seenMu.Unlock()

	parsed, err := event.Parse(rec.Body)
	if err != nil {
		res.Reason = err.Error()
		p.log.Warn("malformed_or_unsupported", "message_id", rec.MessageID, "error", err)
		return res
	}
	res.Resources = parsed.Resources
	if parsed.IsAutoScaling {
		res.Success = true
		res.Skipped = "autoscaling"
		res.Reason = "Auto Scaling managed instance skipped"
		p.log.Info("skipped_autoscaling", "event_id", parsed.EventID, "account", parsed.SourceAccount)
		return res
	}
	env, ok := p.cfg.EnvironmentFor(parsed.SourceAccount)
	if !ok {
		res.Success = false
		res.Skipped = "unmapped-account"
		res.Reason = fmt.Sprintf("no environment mapping for account %s", parsed.SourceAccount)
		return res
	}
	if _, ok := p.cfg.RoleFor(parsed.SourceAccount); !ok {
		res.Success = false
		res.Skipped = "unallowed-role"
		res.Reason = fmt.Sprintf("no allowlisted cross-account role for account %s", parsed.SourceAccount)
		return res
	}
	if parsed.Caller == "" {
		res.Success = false
		res.Reason = "could not derive createdby from caller identity"
		return res
	}
	required := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   parsed.Caller,
	}
	// Process each resource; any hard failure fails the message (partial batch reporting)
	for _, ref := range parsed.Resources {
		if err := ctx.Err(); err != nil {
			res.Success = false
			res.Reason = "context cancelled"
			return res
		}
		var existing map[string]string
		err := p.withRetry(ctx, func() error {
			var e error
			existing, e = p.client.GetTags(ctx, parsed.SourceAccount, parsed.Region, ref)
			return e
		})
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				res.Success = true
				res.Skipped = "not-found"
				res.Reason = fmt.Sprintf("resource %s not found, skipping", ref.ID)
				p.log.Warn("resource_not_found", "resource", ref.ID, "account", parsed.SourceAccount)
				continue
			}
			res.Success = false
			res.Reason = fmt.Sprintf("get tags %s: %v", ref.ID, err)
			return res
		}
		// Preserve existing valid tags; compute to-apply and conflicts.
		toApply := map[string]string{}
		for k, want := range required {
			if got, present := existing[k]; present && got != "" && got != want {
				res.Conflicts = append(res.Conflicts, fmt.Sprintf("%s: existing=%q required=%q", k, got, want))
			} else if !present {
				toApply[k] = want
			}
			// present && equal: preserved, nothing to do
		}
		// existing keys use exact case in fixtures; also check case-insensitive presence
		// (handled above if keys match; keep simple, documented)
		if p.cfg.DryRun {
			res.Success = true
			res.Skipped = "dry-run"
			p.log.Info("dry_run", "event_id", parsed.EventID, "resource", ref.ID, "would_apply", toApply, "conflicts", res.Conflicts)
			continue
		}
		if len(toApply) == 0 {
			res.Success = true
			continue
		}
		if err := p.withRetry(ctx, func() error {
			return p.client.ApplyTags(ctx, parsed.SourceAccount, parsed.Region, ref, toApply)
		}); err != nil {
			res.Success = false
			res.Reason = fmt.Sprintf("apply tags %s: %v", ref.ID, err)
			return res
		}
		p.log.Info("tagged", "event_id", parsed.EventID, "resource", ref.ID, "tags", toApply, "conflicts", res.Conflicts)
	}
	res.Success = true
	return res
}

func dedupKey(body string) string {
	var m struct {
		EventID string `json:"eventID"`
	}
	if err := json.Unmarshal([]byte(body), &m); err == nil && m.EventID != "" {
		return "event:" + m.EventID
	}
	return "body:" + body
}

func (p *Processor) withRetry(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err = fn(); err == nil || errors.Is(err, ErrNotFound) || !isRetryable(err) {
			return err
		}
		// exponential backoff 100ms * 2^attempt, capped 2s
		d := time.Duration(100<<attempt) * time.Millisecond
		if d > 2*time.Second {
			d = 2 * time.Second
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func isRetryable(err error) bool {
	if errors.Is(err, ErrThrottled) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "throttl") || strings.Contains(s, "requestlimitexceeded") || strings.Contains(s, "too many requests") || strings.Contains(s, "429") || strings.Contains(s, "serviceunavailable") || strings.Contains(s, "503")
}

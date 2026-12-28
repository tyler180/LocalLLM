package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"tagcompliance/internal/config"
	"tagcompliance/internal/tagging"
)

// BatchItemFailure mirrors Lambda's partial-response shape.
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}
type PartialResponse struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}

type Processor struct {
	cfg     *config.Config
	factory tagging.Factory
	log     *slog.Logger
	// in-flight dedup: key -> done channel carrying the outcome error.
	mu       sync.Mutex
	inflight map[string]*dedupEntry
}

type dedupEntry struct {
	done chan error
}

func NewProcessor(cfg *config.Config, factory tagging.Factory, log *slog.Logger) *Processor {
	if log == nil {
		log = slog.Default()
	}
	return &Processor{cfg: cfg, factory: factory, log: log, inflight: map[string]*dedupEntry{}}
}

// Process handles one SQS event, tagging every target of every record.
// It returns the records that failed (for ReportBatchItemFailures) rather
// than failing the whole batch.
func (p *Processor) Process(ctx context.Context, ev SQSEvent) PartialResponse {
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []BatchItemFailure
	for _, rec := range ev.Records {
		if ctx.Err() != nil {
			mu.Lock()
			failures = append(failures, BatchItemFailure{ItemIdentifier: rec.MessageID})
			mu.Unlock()
			continue
		}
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
			if err := p.processRecord(ctx, rec); err != nil {
				p.log.Error("record failed", "messageId", rec.MessageID, "error", err)
				mu.Lock()
				failures = append(failures, BatchItemFailure{ItemIdentifier: rec.MessageID})
				mu.Unlock()
			}
		}(rec)
	}
	wg.Wait()
	return PartialResponse{BatchItemFailures: failures}
}

func (p *Processor) processRecord(ctx context.Context, rec SQSRecord) error {
	pe, err := ParseEventBridgeMessage(rec.Body)
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if pe.SkipASG {
		p.log.Info("skipping Auto Scaling managed event", "eventID", pe.EventID, "eventName", pe.EventName)
		return nil
	}
	env, ok := p.cfg.EnvFor(pe.SourceAccount)
	if !ok {
		return fmt.Errorf("account %s not in environment mapping", pe.SourceAccount)
	}
	// Cross-account role allowlist: if the caller used an assumed role in a
	// foreign account, only proceed when its ARN is allowlisted.
	if pe.RoleARN != "" && p.cfg.OwnAccountID != "" && pe.SourceAccount != p.cfg.OwnAccountID && len(p.cfg.AllowlistedRoles) > 0 && !p.cfg.RoleAllowed(pe.RoleARN) {
		return fmt.Errorf("assumed role %s not allowlisted for account %s", pe.RoleARN, pe.SourceAccount)
	}
	tagger, err := p.factory(pe.SourceAccount, pe.Region)
	if err != nil {
		return fmt.Errorf("tagger factory: %w", err)
	}
	desired := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   pe.CreatedBy,
	}
	for _, ts := range pe.Targets {
		t := tagging.Target{Kind: tagging.Kind(ts.Kind), ResourceID: ts.ResourceID, AccountID: pe.SourceAccount, Region: pe.Region}
		// Expand RDS identifier via the tagger's GetTags (resolves ARN).
		if err := p.tagOne(ctx, tagger, t, desired, pe); err != nil {
			return fmt.Errorf("target %s/%s: %w", t.Kind, t.ResourceID, err)
		}
	}
	return nil
}

func (p *Processor) tagOne(ctx context.Context, tagger tagging.Tagger, t tagging.Target, desired map[string]string, pe *parsedEvent) error {
	key := fmt.Sprintf("%s|%s|%s|%s|%s", t.AccountID, t.Region, t.Kind, t.ResourceID, pe.EventID)
	p.mu.Lock()
	if e, ok := p.inflight[key]; ok {
		p.mu.Unlock()
		<-e.done
		p.log.Info("duplicate delivery coalesced", "resource", t.ResourceID, "eventID", pe.EventID)
		return nil // first attempt owns the outcome; duplicates are idempotent retries
	}
	e := &dedupEntry{done: make(chan error)}
	p.inflight[key] = e
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.inflight, key)
		p.mu.Unlock()
		close(e.done)
	}()

	var err error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		err = p.attemptTag(ctx, tagger, t, desired)
		if err == nil || !isRetryable(err) || ctx.Err() != nil {
			break
		}
		delay := time.Duration(p.cfg.RetryBaseDelayMS) * time.Duration(1<<attempt)
		p.log.Warn("retryable error, backing off", "resource", t.ResourceID, "attempt", attempt+1, "delay", delay, "error", err)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (p *Processor) attemptTag(ctx context.Context, tagger tagging.Tagger, t tagging.Target, desired map[string]string) error {
	existing, exists, err := tagger.GetTags(ctx, t)
	if err != nil {
		return err
	}
	if !exists {
		p.log.Warn("resource not found, skipping", "resource", t.ResourceID, "kind", t.Kind)
		return nil
	}
	toSet := map[string]string{}
	var conflicts []string
	for k, want := range desired {
		if have, ok := existing[k]; ok && have != "" {
			if have != want {
				conflicts = append(conflicts, fmt.Sprintf("%s: existing=%q desired=%q", k, have, want))
			}
			continue // preserve existing valid tag
		}
		toSet[k] = want
	}
	if len(conflicts) > 0 {
		p.log.Warn("tag conflicts preserved", "resource", t.ResourceID, "conflicts", strings.Join(conflicts, "; "))
	}
	if p.cfg.DryRun {
		p.log.Info("dry-run: would set tags", "resource", t.ResourceID, "kind", t.Kind, "planned", toSet)
		return nil
	}
	if len(toSet) == 0 {
		p.log.Info("tags already compliant", "resource", t.ResourceID)
		return nil
	}
	if err := tagger.SetTags(ctx, t, toSet); err != nil {
		return err
	}
	p.log.Info("tags applied", "resource", t.ResourceID, "kind", t.Kind, "set", toSet)
	return nil
}

func isRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := err.Error()
	for _, s := range []string{"Throttling", "ThrottlingException", "RequestLimitExceeded", "TooManyRequests", "ServiceUnavailable", "InternalError", "request limit exceeded", "429", "503"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

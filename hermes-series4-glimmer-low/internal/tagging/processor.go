package tagging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// ErrNotFound marks a permanently missing resource (skip, not retry).
var ErrNotFound = errors.New("resource not found")

func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) || isNotFoundText(err) }

func isNotFoundText(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return contains(s, "NotFound") || contains(s, "InvalidDBInstanceIdentifier") || contains(s, "does not exist")
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func IsThrottling(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return contains(s, "Throttling") || contains(s, "RequestLimitExceeded") || contains(s, "TooManyRequests")
}

type Record struct {
	MessageID string
	Body      string
}

type BatchResult struct {
	BatchItemFailures []string // message IDs to leave on queue / retry
}

// Processor resolves a target-account client via a factory keyed by
// (account, region). The factory is expected to AssumeRole only into
// allowlisted roles; the processor refuses non-allowlisted accounts.
type Processor struct {
	cfg      Config
	factory  func(account, region string) (EC2Client, RDSClient, error)
	log      *slog.Logger
	sem      chan struct{}
	mu       sync.Mutex
	inflight map[string]bool // eventID+resource dedup within process lifetime
	seen     map[string]bool
}

func NewProcessor(cfg Config, factory func(string, string) (EC2Client, RDSClient, error), log *slog.Logger) *Processor {
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 3
	}
	if log == nil {
		log = slog.Default()
	}
	return &Processor{cfg: cfg, factory: factory, log: log, sem: make(chan struct{}, 5), inflight: map[string]bool{}, seen: map[string]bool{}}
}

// Handle processes a batch concurrently (max 5 in flight), honouring ctx
// cancellation, and reports only failed message IDs.
func (p *Processor) Handle(ctx context.Context, records []Record) BatchResult {
	type outcome struct {
		idx int
		err error
	}
	results := make(chan outcome, len(records))
	var wg sync.WaitGroup
	for i, r := range records {
		wg.Add(1)
		go func(idx int, rec Record) {
			defer wg.Done()
			if err := ctx.Err(); err != nil {
				results <- outcome{idx, err}
				return
			}
			select {
			case p.sem <- struct{}{}:
				defer func() { <-p.sem }()
			case <-ctx.Done():
				results <- outcome{idx, ctx.Err()}
				return
			}
			results <- outcome{idx, p.process(ctx, rec)}
		}(i, r)
	}
	go func() { wg.Wait(); close(results) }()
	var failures []string
	for o := range results {
		if o.err != nil {
			p.log.Warn("record failed", "message_id", records[o.idx].MessageID, "error", o.err)
			failures = append(failures, records[o.idx].MessageID)
		}
	}
	if len(failures) == 0 {
		return BatchResult{}
	}
	return BatchResult{BatchItemFailures: failures}
}

func (p *Processor) process(ctx context.Context, rec Record) error {
	ev, err := ParseEvent(rec.Body)
	if err != nil {
		p.log.Warn("malformed message", "message_id", rec.MessageID, "error", err)
		return err
	}
	refs := ev.ExtractedResources()
	if len(refs) == 0 {
		p.log.Info("no target resources", "event_name", ev.EventName, "event_id", ev.EventID)
		return nil // not our event shape; ack it
	}
	acct := ev.AccountID()
	env, ok := p.cfg.AccountEnvironments[acct]
	if !ok || !ValidEnv(env) {
		return fmt.Errorf("account %s has no valid dev/qa/prod mapping", acct)
	}
	role, ok := p.cfg.AllowedRoles[acct]
	if !ok || role == "" {
		return fmt.Errorf("account %s is not in the cross-account role allowlist", acct)
	}
	_ = role // factory enforces; logged below for audit
	createdBy := ev.CreatedBy()
	if createdBy == "" {
		return fmt.Errorf("cannot derive createdby from userIdentity")
	}
	ec2c, rdsc, err := p.factory(acct, ev.Region())
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := p.tagOne(ctx, ev, ref, acct, env, createdBy, ec2c, rdsc); err != nil {
			return err
		}
	}
	return nil
}

func (p *Processor) tagOne(ctx context.Context, ev *Event, ref ResourceRef, acct, env, createdBy string, ec2c EC2Client, rdsc RDSClient) error {
	key := ev.EventID + "|" + ref.Type + "|" + ref.ID
	p.mu.Lock()
	if p.seen[key] {
		p.mu.Unlock()
		p.log.Info("duplicate delivery skipped", "event_id", ev.EventID, "resource", ref.ID)
		return nil
	}
	if p.inflight[key] {
		p.mu.Unlock()
		return nil // another goroutine is handling it; ack this copy
	}
	p.inflight[key] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.inflight, key)
		p.mu.Unlock()
	}()

	var existing map[string]string
	var asManaged bool
	var err error
	switch ref.Type {
	case "instance":
		err = p.withRetry(ctx, func() error {
			var e error
			existing, asManaged, e = ec2c.GetInstance(ctx, ref.ID)
			return e
		})
		if asManaged {
			p.log.Info("skipping Auto Scaling managed instance", "instance_id", ref.ID)
			p.markSeen(key)
			return nil
		}
	case "volume":
		err = p.withRetry(ctx, func() error {
			var e error
			existing, e = ec2c.CreateVolumeTags(ctx, ref.ID)
			return e
		})
	case "dbinstance":
		err = p.withRetry(ctx, func() error {
			var e error
			existing, e = rdsc.GetDBInstanceTags(ctx, ref.ID)
			return e
		})
	}
	if err != nil {
		if IsNotFound(err) {
			p.log.Info("resource missing, skipping", "resource", ref.ID, "error", err)
			p.markSeen(key)
			return nil
		}
		return err
	}
	desired := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   createdBy,
	}
	// Preserve existing valid tags; report conflicts instead of overwriting.
	toApply := map[string]string{}
	for k, want := range desired {
		if cur, present := existing[k]; present {
			if cur != want {
				p.log.Warn("tag conflict preserved", "resource", ref.ID, "key", k, "existing", cur, "desired", want)
			}
			continue
		}
		toApply[k] = want
	}
	if len(toApply) == 0 {
		p.log.Info("already compliant", "resource", ref.ID)
		p.markSeen(key)
		return nil
	}
	if p.cfg.DryRun {
		p.log.Info("dry-run would apply tags", "resource", ref.ID, "tags", toApply, "account", acct, "region", ev.Region())
		p.markSeen(key)
		return nil
	}
	err = p.withRetry(ctx, func() error {
		switch ref.Type {
		case "instance":
			return ec2c.CreateTags(ctx, ref.ID, toApply)
		case "volume":
			// Reuse CreateTags semantics via volume-specific path below.
			return ec2c.ApplyVolumeTags(ctx, ref.ID, toApply)
		case "dbinstance":
			return rdsc.AddTags(ctx, ref.ID, toApply)
		}
		return nil
	})
	if err != nil {
		return err
	}
	p.log.Info("tags applied", "resource", ref.ID, "tags", toApply, "account", acct, "region", ev.Region(), "dry_run", false)
	p.markSeen(key)
	return nil
}

func (p *Processor) markSeen(key string) {
	p.mu.Lock()
	p.seen[key] = true
	p.mu.Unlock()
}

func (p *Processor) withRetry(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		err = fn()
		if err == nil || IsNotFound(err) || !IsThrottling(err) {
			return err
		}
		if attempt == p.cfg.MaxRetries {
			break
		}
		delay := time.Duration(1<<attempt) * 100 * time.Millisecond
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

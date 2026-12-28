package tagging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
)

// ResourceTagger abstracts the per-account, per-region tagging APIs.
// The real implementation (internal/awsclient) talks EC2/RDS with assumed
// role credentials; tests use a fake.
type ResourceTagger interface {
	// GetExistingTags returns current tags for ref.
	GetExistingTags(ctx context.Context, ref events.ResourceRef) (map[string]string, error)
	// ApplyTags adds tags. Implementations must not overwrite existing
	// keys; the processor only passes keys that are absent.
	ApplyTags(ctx context.Context, ref events.ResourceRef, tags map[string]string) error
	// IsAutoScalingManaged reports whether an EC2 instance is managed by
	// Auto Scaling (aws:autoscaling:groupName tag). Always false for
	// non-EC2 kinds.
	IsAutoScalingManaged(ctx context.Context, ref events.ResourceRef) (bool, error)
}

// TaggerFactory builds a ResourceTagger for a source account+region. It
// must only succeed for allowlisted accounts (see config.RoleFor).
type TaggerFactory interface {
	TaggerFor(ctx context.Context, account, region string) (ResourceTagger, error)
}

// ErrNotAllowlisted is returned when the source account has no allowlisted
// role. Non-retryable: retrying cannot change the allowlist.
var ErrNotAllowlisted = errors.New("source account not allowlisted")

// Outcome is the per-resource / per-event result recorded in structured logs.
type Outcome string

const (
	OutcomeTagged    Outcome = "tagged"
	OutcomeDryRun    Outcome = "dry-run"
	OutcomeSkipped   Outcome = "skipped"
	OutcomeDuplicate Outcome = "duplicate"
	OutcomeNotFound  Outcome = "not-found"
	OutcomeConflict  Outcome = "conflict"
	OutcomeUnchanged Outcome = "unchanged"
)

// ResourceResult describes what happened to one resource.
type ResourceResult struct {
	Ref       events.ResourceRef
	Outcome   Outcome
	Added     map[string]string
	Conflicts map[string]string // key -> existing value that was preserved
	Reason    string
}

// EventResult summarizes processing of one CloudTrail event.
type EventResult struct {
	EventID   string
	Account   string
	Region    string
	EventName string
	Resources []ResourceResult
	Skipped   string // non-empty when the whole event was skipped
}

// Processor enforces the tagging policy for parsed CloudTrail events.
type Processor struct {
	cfg     config.Config
	factory TaggerFactory
	log     *slog.Logger
	mu      sync.Mutex
	cache   map[string]ResourceTagger // "account|region" -> tagger
}

func NewProcessor(cfg config.Config, factory TaggerFactory, log *slog.Logger) *Processor {
	if log == nil {
		log = slog.Default()
	}
	return &Processor{cfg: cfg, factory: factory, log: log, cache: map[string]ResourceTagger{}}
}

func (p *Processor) taggerFor(ctx context.Context, account, region string) (ResourceTagger, error) {
	key := account + "|" + region
	p.mu.Lock()
	if t, ok := p.cache[key]; ok {
		p.mu.Unlock()
		return t, nil
	}
	p.mu.Unlock()
	t, err := p.factory.TaggerFor(ctx, account, region)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.cache[key] = t
	p.mu.Unlock()
	return t, nil
}

// Process applies the policy to one parsed event. A non-nil error means
// "retry this SQS message" (throttling / transient API failure); the handler
// reports it as a batch-item failure. Skips, conflicts, dry-runs and
// not-found resources return a nil error: they are final.
func (p *Processor) Process(ctx context.Context, ev *events.ParsedEvent) (*EventResult, error) {
	res := &EventResult{EventID: ev.EventID, Account: ev.SourceAccount, Region: ev.Region, EventName: ev.EventName}
	attrs := []any{
		"event_id", ev.EventID, "event_name", ev.EventName,
		"account", ev.SourceAccount, "region", ev.Region,
	}

	env, ok := p.cfg.EnvironmentFor(ev.SourceAccount)
	if !ok {
		res.Skipped = "account not in ACCOUNT_ENV_MAP"
		p.log.Warn("skip: account has no environment mapping", append(attrs, "reason", res.Skipped)...)
		return res, nil
	}
	if _, ok := p.cfg.RoleFor(ev.SourceAccount); !ok {
		res.Skipped = "account not allowlisted for cross-account role"
		p.log.Warn("skip: account not allowlisted", append(attrs, "reason", res.Skipped)...)
		return res, nil
	}
	if ev.Caller == "" {
		res.Skipped = "no caller identity to derive createdby"
		p.log.Warn("skip: missing caller", append(attrs, "reason", res.Skipped)...)
		return res, nil
	}

	desired := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   ev.Caller,
	}

	tagger, err := p.taggerFor(ctx, ev.SourceAccount, ev.Region)
	if err != nil {
		if errors.Is(err, ErrNotAllowlisted) {
			res.Skipped = "tagger factory refused (not allowlisted)"
			return res, nil
		}
		return res, fmt.Errorf("build tagger for %s/%s: %w", ev.SourceAccount, ev.Region, err)
	}

	for _, ref := range ev.Resources {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		rr, err := p.processResource(ctx, tagger, ev, ref, desired)
		if err != nil {
			// A retryable failure on any resource fails the whole batch
			// item (the event is redelivered whole; already-tagged
			// resources are then no-ops because their tags now match).
			return res, err
		}
		res.Resources = append(res.Resources, rr)
	}
	p.log.Info("event processed", append(attrs,
		"dry_run", p.cfg.DryRun, "environment", env, "resources", len(res.Resources))...)
	return res, nil
}

func (p *Processor) processResource(ctx context.Context, tagger ResourceTagger, ev *events.ParsedEvent, ref events.ResourceRef, desired map[string]string) (ResourceResult, error) {
	rr := ResourceResult{Ref: ref}
	attrs := []any{"event_id", ev.EventID, "account", ev.SourceAccount, "region", ev.Region,
		"resource_kind", string(ref.Kind), "resource_id", ref.ID}

	// Auto Scaling detection from the CloudTrail caller, before any API call.
	if ref.Kind == events.KindEC2Instance && ev.FromAutoScaling {
		rr.Outcome, rr.Reason = OutcomeSkipped, "caller is autoscaling service"
		p.log.Info("skip autoscaling-managed instance (event)", append(attrs, "reason", rr.Reason)...)
		return rr, nil
	}

	if ref.Kind == events.KindEC2Instance {
		managed, err := tagger.IsAutoScalingManaged(ctx, ref)
		if err != nil {
			if IsNotFound(err) {
				rr.Outcome, rr.Reason = OutcomeNotFound, err.Error()
				p.log.Warn("resource not found", append(attrs, "error", err.Error())...)
				return rr, nil
			}
			return rr, fmt.Errorf("check autoscaling for %s: %w", ref.ID, err)
		}
		if managed {
			rr.Outcome, rr.Reason = OutcomeSkipped, "instance has aws:autoscaling:groupName tag"
			p.log.Info("skip autoscaling-managed instance", append(attrs, "reason", rr.Reason)...)
			return rr, nil
		}
	}

	existing, err := tagger.GetExistingTags(ctx, ref)
	if err != nil {
		if IsNotFound(err) {
			rr.Outcome, rr.Reason = OutcomeNotFound, err.Error()
			p.log.Warn("resource not found", append(attrs, "error", err.Error())...)
			return rr, nil
		}
		return rr, fmt.Errorf("get existing tags for %s: %w", ref.ID, err)
	}

	toAdd := map[string]string{}
	conflicts := map[string]string{}
	for _, k := range sortedKeys(desired) {
		if cur, ok := existing[k]; ok {
			if cur != desired[k] {
				conflicts[k] = cur // preserve existing, report conflict
			}
			continue
		}
		toAdd[k] = desired[k]
	}
	rr.Conflicts = conflicts
	rr.Added = toAdd

	if len(conflicts) > 0 {
		p.log.Warn("tag conflict: preserving existing values", append(attrs, "conflicts", conflicts)...)
	}

	if len(toAdd) == 0 {
		if len(conflicts) > 0 {
			rr.Outcome = OutcomeConflict
		} else {
			rr.Outcome = OutcomeUnchanged
		}
		p.log.Info("no tags to add", append(attrs, "outcome", string(rr.Outcome))...)
		return rr, nil
	}

	if p.cfg.DryRun {
		rr.Outcome = OutcomeDryRun
		p.log.Info("dry-run: would add tags", append(attrs, "would_add", toAdd)...)
		return rr, nil
	}

	if err := tagger.ApplyTags(ctx, ref, toAdd); err != nil {
		if IsNotFound(err) {
			rr.Outcome, rr.Reason = OutcomeNotFound, err.Error()
			p.log.Warn("resource not found at apply", append(attrs, "error", err.Error())...)
			return rr, nil
		}
		return rr, fmt.Errorf("apply tags to %s: %w", ref.ID, err)
	}
	rr.Outcome = OutcomeTagged
	p.log.Info("tags applied", append(attrs, "added", toAdd)...)
	return rr, nil
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

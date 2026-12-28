package tagging

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"tagpipeline/internal/config"
	"tagpipeline/internal/event"
)

// ErrNotFound indicates the resource does not exist (anymore).
var ErrNotFound = errors.New("resource not found")

// ErrThrottled indicates a retryable throttling error from AWS.
var ErrThrottled = errors.New("throttled")

// IsRetryable reports whether err should be returned as a batch item
// failure so SQS redrives it (rather than dropping to the DLQ early).
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrThrottled) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"Throttling", "RequestLimitExceeded", "TooManyRequests", "429", "RequestThrottled"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	// 5xx-style transient failures.
	for _, s := range []string{"503", "502", "ServiceUnavailable", "InternalError"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// Client abstracts AWS tagging APIs so tests can use a fake.
type Client interface {
	// ExistingTags returns current tags for a resource.
	ExistingTags(ctx context.Context, accountID, region string, t event.Target) (map[string]string, error)
	// IsAutoscalingManaged reports whether an EC2 instance is ASG-managed.
	IsAutoscalingManaged(ctx context.Context, accountID, region, instanceID string) (bool, error)
	// ApplyTags writes the given tags, replacing only the supplied keys.
	ApplyTags(ctx context.Context, accountID, region string, t event.Target, tags map[string]string) error
}

// Result describes what happened for one resource.
type Result struct {
	Target     event.Target
	Skipped    string // reason, if skipped
	WouldWrite map[string]string
	Written    map[string]string
	Conflicts  []string
	DryRun     bool
}

// Processor applies compliance tags to resources created by CloudTrail events.
type Processor struct {
	cfg    config.Config
	client Client
}

func New(cfg config.Config, client Client) *Processor {
	return &Processor{cfg: cfg, client: client}
}

// Process handles one parsed event, tagging every target in it.
// A missing resource or ASG-managed instance is a skip, not an error.
// Tagging API errors propagate; the caller decides retryability.
func (p *Processor) Process(ctx context.Context, ev event.ParsedEvent) ([]Result, error) {
	env, ok := p.cfg.EnvironmentFor(ev.AccountID)
	if !ok {
		return nil, fmt.Errorf("account %s has no configured environment; skipping", ev.AccountID)
	}
	desired := map[string]string{
		"environment": env,
		"managedby":   p.cfg.ManagedBy,
		"createdby":   ev.Caller,
	}
	var results []Result
	for _, tgt := range ev.Targets {
		tgt.Region = ev.Region
		tgt.AccountID = ev.AccountID
		if tgt.Type == event.ResourceEC2Instance {
			managed, err := p.client.IsAutoscalingManaged(ctx, ev.AccountID, ev.Region, tgt.ID)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					results = append(results, Result{Target: tgt, Skipped: "resource not found"})
					continue
				}
				return nil, fmt.Errorf("check ASG status for %s: %w", tgt.ID, err)
			}
			if managed {
				results = append(results, Result{Target: tgt, Skipped: "auto scaling managed"})
				continue
			}
		}
		existing, err := p.client.ExistingTags(ctx, ev.AccountID, ev.Region, tgt)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				results = append(results, Result{Target: tgt, Skipped: "resource not found"})
				continue
			}
			return nil, fmt.Errorf("read tags for %s: %w", tgt.ID, err)
		}
		// Preserve existing valid (non-empty) values; report conflicts
		// where an existing value differs from the desired one.
		var toWrite map[string]string
		var conflicts []string
		for k, want := range desired {
			if cur, present := existing[k]; present && cur != "" {
				if cur != want {
					conflicts = append(conflicts, fmt.Sprintf("%s: existing %q != desired %q", k, cur, want))
				}
				continue // preserve existing
			}
			if toWrite == nil {
				toWrite = map[string]string{}
			}
			toWrite[k] = want
		}
		res := Result{Target: tgt, Conflicts: conflicts, DryRun: p.cfg.DryRun, WouldWrite: toWrite}
		if len(toWrite) == 0 {
			results = append(results, res)
			continue
		}
		if p.cfg.DryRun {
			results = append(results, res)
			continue
		}
		if err := p.client.ApplyTags(ctx, ev.AccountID, ev.Region, tgt, toWrite); err != nil {
			return nil, fmt.Errorf("apply tags to %s: %w", tgt.ID, err)
		}
		res.Written = toWrite
		results = append(results, res)
	}
	return results, nil
}

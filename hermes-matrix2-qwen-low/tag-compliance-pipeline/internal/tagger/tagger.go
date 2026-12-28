// Package tagger computes the desired tag plan for a created resource and
// applies it through the AWS APIs. It is transport-agnostic: all AWS calls go
// through small interfaces so tests can use fakes.
package tagger

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

// Tag is a key/value pair.
type Tag struct {
	Key   string
	Value string
}

// TaggedResource is the subset of an existing resource the pipeline needs.
type TaggedResource struct {
	ID   string
	Tags []Tag // current tags as returned by AWS
}

// ResourceKind distinguishes EC2 vs RDS for describe/create-tag calls.
type ResourceKind string

const (
	KindEC2Instance ResourceKind = "ec2-instance"
	KindEC2Volume   ResourceKind = "ec2-volume"
	KindRDSDB       ResourceKind = "rds-db-instance"
)

// ResourceClient abstracts describe + tag operations across accounts.
// Implementations must implement assume-role targeting: Account and RoleARN
// say which principal to act as. RoleARN empty means the current (Lambda) role.
type ResourceClient interface {
	Describe(ctx context.Context, account, roleARN, region string, kind ResourceKind, id string) (*TaggedResource, error)
	CreateTags(ctx context.Context, account, roleARN, region string, kind ResourceKind, id string, tags []Tag) error
}

// Not retriable: resource truly missing. Retriable: throttling/transient.
var (
	ErrResourceNotFound = errors.New("resource not found")
)

// ThrottleError marks a retriable AWS throttling failure.
type ThrottleError struct{ Op string }

func (e *ThrottleError) Error() string { return fmt.Sprintf("throttled during %s", e.Op) }

// IsRetriable reports whether the error is worth retrying with backoff.
func IsRetriable(err error) bool {
	var te *ThrottleError
	if errors.As(err, &te) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "throttl") ||
		strings.Contains(msg, "requestlimitexceeded") ||
		strings.Contains(msg, "internal server error") ||
		strings.Contains(msg, "temporary failure") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "connection reset")
}

// Plan describes the outcome for one resource.
type Plan struct {
	ResourceID string
	Add        []Tag // tags to create
	Preserved  []Tag // existing valid tags kept as-is
	Conflicts  []Tag // existing tags that disagree with required values
	Skipped    bool  // e.g. Auto Scaling managed
	SkipReason string
}

// Computed is the full decision for one event.
type Computed struct {
	EventID string
	Kind    ResourceKind
	Plans   []Plan
}

// Planner turns events + config into a Plan per resource.
type Planner struct {
	// EnvironmentFn maps accountID -> environment (lower-case dev/qa/prod).
	EnvironmentFn func(accountID string) string
	// ManagedByValue is written to managedby.
	ManagedByValue string
	// RequiredTags is the ordered list of required keys.
	RequiredTags []string
	// DryRun suppresses CreateTags calls.
	DryRun bool
}

// Required computes the required tag set for an event.
func (p *Planner) Required(e *events.Event) []Tag {
	env := p.EnvironmentFn(e.AccountID)
	createdby := events.DerivedCreatedFrom(e)
	tags := []Tag{
		{Key: "environment", Value: env},
		{Key: "createdby", Value: createdby},
		{Key: "managedby", Value: p.ManagedByValue},
	}
	// Drop empties (e.g. unmapped environment) so we never write empty tags.
	out := tags[:0:0]
	for _, t := range tags {
		if strings.TrimSpace(t.Value) != "" {
			out = append(out, t)
		}
	}
	return out
}

// PlanFor computes desired changes for every resource in the event, given the
// current state of each resource. Resources whose current tags already satisfy
// the plan produce an empty Add list (idempotent re-delivery safe).
//
// existing is keyed by resource ID; a nil entry means "not found".
func (p *Planner) PlanFor(e *events.Event, kind ResourceKind, existing map[string]*TaggedResource, autoscalingGroupIDs map[string]bool) []Plan {
	required := p.Required(e)
	reqMap := map[string]string{}
	for _, t := range required {
		reqMap[t.Key] = t.Value
	}

	plans := make([]Plan, 0, len(e.ResourceIDs))
	for _, id := range e.ResourceIDs {
		pl := Plan{ResourceID: id}

		// Skip Auto Scaling managed instances (never re-tag those by hand).
		if autoscalingGroupIDs[id] {
			pl.Skipped = true
			pl.SkipReason = "auto-scaling-managed"
			plans = append(plans, pl)
			continue
		}

		res := existing[id]
		if res == nil {
			// Missing resource: report as conflict-free no-op with reason.
			pl.Skipped = true
			pl.SkipReason = "resource-not-found"
			plans = append(plans, pl)
			continue
		}

		cur := map[string]string{}
		for _, t := range res.Tags {
			cur[strings.ToLower(t.Key)] = t.Value
		}
		for _, rt := range required {
			if have, ok := cur[rt.Key]; ok {
				if have == rt.Value {
					pl.Preserved = append(pl.Preserved, rt) // already correct
				} else {
					pl.Conflicts = append(pl.Conflicts, Tag{Key: rt.Key, Value: have})
				}
			} else {
				pl.Add = append(pl.Add, rt)
			}
		}
		plans = append(plans, pl)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].ResourceID < plans[j].ResourceID })
	return plans
}

// Result summarizes the application of a plan.
type Result struct {
	ResourceID string
	Applied    []Tag
	Conflicts  []Tag
	Skipped    bool
	SkipReason string
	DryRun     bool
	Err        error
}

// Applier applies plans via a ResourceClient, honoring cancellation and retry policy.
type Applier struct {
	Client      ResourceClient
	DryRun      bool
	MaxAttempts int
}

// Apply enforces one plan. Conflicting tags are reported but never overwritten:
// the pipeline adds missing tags and preserves existing valid ones; conflicting
// values are surfaced in the result and logged, and the message is NOT failed
// (tag conflict is a policy signal, not a processing error).
func (a *Applier) Apply(ctx context.Context, account, roleARN, region string, kind ResourceKind, pl Plan) Result {
	res := Result{ResourceID: pl.ResourceID, Conflicts: pl.Conflicts, Skipped: pl.Skipped, SkipReason: pl.SkipReason, DryRun: a.DryRun}
	if pl.Skipped {
		return res
	}
	if len(pl.Add) == 0 {
		res.Applied = pl.Preserved
		return res
	}
	if a.DryRun {
		res.Applied = pl.Add
		return res
	}

	var lastErr error
	for attempt := 1; attempt <= a.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			res.Err = err
			return res
		}
		lastErr = a.Client.CreateTags(ctx, account, roleARN, region, kind, pl.ResourceID, pl.Add)
		if lastErr == nil {
			res.Applied = pl.Add
			return res
		}
		if !IsRetriable(lastErr) {
			res.Err = fmt.Errorf("create tags (non-retriable): %w", lastErr)
			return res
		}
		// linear backoff with jitter-free deterministic spacing for testability
		select {
		case <-ctx.Done():
			res.Err = ctx.Err()
			return res
		case <-backoff(ctx, attempt):
		}
	}
	res.Err = fmt.Errorf("create tags after %d attempts: %w", a.MaxAttempts, lastErr)
	return res
}

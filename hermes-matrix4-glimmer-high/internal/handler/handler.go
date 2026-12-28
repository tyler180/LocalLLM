// Package handler implements the SQS-driven Lambda handler: bounded
// concurrency (5), per-record isolation, partial batch failure reporting
// (ReportBatchItemFailures), duplicate suppression within an invocation,
// dry-run support, and structured JSON logs via slog.
package handler

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/aws/aws-lambda-go/events"

	"example.com/tag-compliance/internal/config"
	"example.com/tag-compliance/internal/eventparse"
	"example.com/tag-compliance/internal/retry"
	"example.com/tag-compliance/internal/tagging"
)

// MaxConcurrency bounds parallel record processing.
const MaxConcurrency = 5

// TaggingClient is the AWS surface the handler needs. The real
// implementation lives in internal/awsclients; tests use a fake. It is
// keyed by (region, account) so the implementation can assume the
// allowlisted role for cross-account resources.
type TaggingClient interface {
	// ExistingTags returns the resource's current tags and, for RDS, its
	// ARN (needed by AddTagsToResource). found=false means the resource
	// no longer exists.
	ExistingTags(ctx context.Context, accountID, region string, rt eventparse.ResourceType, resourceID string) (tags map[string]string, arn string, found bool, err error)
	// ApplyTags writes tags (CreateTags for EC2, AddTagsToResource for RDS).
	ApplyTags(ctx context.Context, accountID, region string, rt eventparse.ResourceType, resourceID, arn string, tags map[string]string) error
}

// Handler processes one SQSEvent.
type Handler struct {
	cfg    config.Config
	client TaggingClient
	log    *slog.Logger
	retry  retry.Options
}

// New builds a Handler.
func New(cfg config.Config, client TaggingClient, log *slog.Logger, retryOpts retry.Options) *Handler {
	if log == nil {
		log = slog.Default()
	}
	if retryOpts.MaxAttempts == 0 {
		retryOpts = retry.DefaultOptions()
	}
	return &Handler{cfg: cfg, client: client, log: log, retry: retryOpts}
}

// Process handles a batch of SQS records. Records are processed
// concurrently (at most MaxConcurrency), each in isolation: a failure on
// one record never fails the others. Only records that need another
// attempt are returned in BatchItemFailures; terminal outcomes
// (malformed-but-unparsable handled below, missing resource, unknown
// event type, ASG skip, conflicts, dry-run) are acknowledged so the
// message is deleted rather than retried forever.
func (h *Handler) Process(ctx context.Context, ev events.SQSEvent) (events.SQSEventResponse, error) {
	if len(ev.Records) == 0 {
		return events.SQSEventResponse{}, nil
	}
	// Dedup within this invocation: the same EventBridge event ID can be
	// delivered twice (SQS is at-least-once). A sync.Map of
	// eventID|resourceID guards the tagging call itself; tagging is also
	// idempotent, so this is a belt-and-braces guard, not the only one.
	var seen sync.Map
	sem := make(chan struct{}, MaxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []events.SQSBatchItemFailure

	for _, rec := range ev.Records {
		wg.Add(1)
		go func(rec events.SQSMessage) {
			defer wg.Done()
			// Bound concurrency; respect cancellation while waiting.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
				return
			}
			if err := h.processRecord(ctx, rec, &seen); err != nil {
				h.log.Warn("record failed, reporting batch item failure",
					"message_id", rec.MessageId, "error", err)
				mu.Lock()
				failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
				mu.Unlock()
			}
		}(rec)
	}
	wg.Wait()
	return events.SQSEventResponse{BatchItemFailures: failures}, nil
}

func (h *Handler) processRecord(ctx context.Context, rec events.SQSMessage, seen *sync.Map) error {
	parsed, err := eventparse.Parse(rec.Body)
	if err != nil {
		if _, unknown := err.(eventparse.UnknownEvent); unknown {
			h.log.Info("ignoring unsupported event type",
				"message_id", rec.MessageId, "error", err.Error())
			return nil // acknowledge: retrying cannot change the type
		}
		if eventparse.IsMalformed(err) {
			h.log.Error("malformed message; reporting failure for DLQ path",
				"message_id", rec.MessageId, "error", err.Error())
			return err
		}
		return err
	}

	env, ok := h.cfg.EnvironmentFor(parsed.AccountID)
	if !ok {
		h.log.Error("source account has no environment mapping",
			"event_id", parsed.EventID, "account", parsed.AccountID)
		return fmt.Errorf("no environment mapping for account %s", parsed.AccountID)
	}
	if h.cfg.ManagedBy == "" {
		return fmt.Errorf("MANAGED_BY is not configured")
	}
	if parsed.Caller == "" {
		return fmt.Errorf("event %s has no derivable caller", parsed.EventID)
	}
	if h.cfg.NeedsAssumeRole(parsed.AccountID) {
		if _, ok := h.cfg.RoleFor(parsed.AccountID); !ok {
			h.log.Error("source account is not on the cross-account role allowlist",
				"event_id", parsed.EventID, "account", parsed.AccountID)
			return fmt.Errorf("account %s is not allowlisted for cross-account tagging", parsed.AccountID)
		}
	}

	desired := tagging.DesiredTags(env, h.cfg.ManagedBy, parsed.Caller)
	var firstErr error
	for _, resourceID := range parsed.ResourceIDs {
		if err := h.processResource(ctx, parsed, resourceID, desired, seen); err != nil {
			h.log.Error("resource tagging failed",
				"event_id", parsed.EventID, "resource_type", parsed.ResourceType,
				"resource_id", resourceID, "account", parsed.AccountID,
				"region", parsed.Region, "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (h *Handler) processResource(ctx context.Context, parsed *eventparse.ParsedEvent, resourceID string, desired map[string]string, seen *sync.Map) error {
	key := parsed.EventID + "|" + string(parsed.ResourceType) + "|" + resourceID
	if _, dup := seen.LoadOrStore(key, struct{}{}); dup {
		h.log.Info("duplicate delivery skipped",
			"event_id", parsed.EventID, "resource_id", resourceID)
		return nil
	}

	var existing map[string]string
	var arn string
	var found bool
	err := retry.Do(ctx, h.retry, func(ctx context.Context) error {
		var err error
		existing, arn, found, err = h.client.ExistingTags(ctx, parsed.AccountID, parsed.Region, parsed.ResourceType, resourceID)
		return err
	})
	if err != nil {
		return err
	}
	if !found {
		h.log.Info("resource not found; acknowledging (terminal)",
			"event_id", parsed.EventID, "resource_type", parsed.ResourceType,
			"resource_id", resourceID, "account", parsed.AccountID, "region", parsed.Region)
		return nil
	}

	plan := tagging.PlanTags(parsed.ResourceType, existing, desired)
	if plan.ASG {
		h.log.Info("skipping Auto Scaling managed instance",
			"event_id", parsed.EventID, "resource_id", resourceID)
		return nil
	}
	if len(plan.Conflicts) > 0 {
		for k, c := range plan.Conflicts {
			h.log.Warn("existing valid tag conflicts with desired value; preserving existing",
				"event_id", parsed.EventID, "resource_id", resourceID,
				"key", k, "existing", c.Existing, "desired", c.Desired)
		}
	}
	if len(plan.Apply) == 0 {
		h.log.Info("resource already compliant",
			"event_id", parsed.EventID, "resource_type", parsed.ResourceType,
			"resource_id", resourceID, "account", parsed.AccountID, "region", parsed.Region,
			"preserved", plan.Preserved)
		return nil
	}
	if h.cfg.DryRun {
		h.log.Info("dry-run: would apply tags",
			"event_id", parsed.EventID, "resource_type", parsed.ResourceType,
			"resource_id", resourceID, "account", parsed.AccountID, "region", parsed.Region,
			"dry_run", true, "would_apply", plan.Apply, "preserved", plan.Preserved)
		return nil
	}
	return retry.Do(ctx, h.retry, func(ctx context.Context) error {
		return h.client.ApplyTags(ctx, parsed.AccountID, parsed.Region, parsed.ResourceType, resourceID, arn, plan.Apply)
	})
}

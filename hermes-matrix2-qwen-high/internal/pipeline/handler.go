package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// Per-message outcome statuses.
const (
	StatusSuccess = "success"
	StatusSkip    = "skip"
	StatusFailure = "failure"
)

// BatchItemFailure identifies one SQS message that should be redelivered.
// It matches the Lambda partial batch failure response contract.
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

// BatchResponse is the Lambda response payload. When BatchItemFailures is
// non-empty, Lambda redelivers only those messages (ReportBatchItemFailures
// must be enabled on the event source mapping).
type BatchResponse struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}

// Result is the per-message processing outcome cached by the deduper.
type Result struct {
	Status string
	Reason string
}

// Handler processes SQS batches of CloudTrail events and enforces the tagging
// policy. It is safe for concurrent use.
type Handler struct {
	cfg     Config
	factory ClientFactory
	log     *slog.Logger
	dedup   *Deduper
	sleep   Sleeper
}

// NewHandler builds a Handler. factory resolves AWS clients; log must not be
// nil in production (slog.Default is used otherwise).
func NewHandler(cfg Config, factory ClientFactory, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	return &Handler{
		cfg:     cfg,
		factory: factory,
		log:     log,
		dedup:   NewDeduper(cfg.DedupTTL, time.Now),
		sleep:   SleepWithContext,
	}
}

// SetSleeper overrides the backoff sleep. Intended for tests; call it before
// the handler is used concurrently.
func (h *Handler) SetSleeper(s Sleeper) { h.sleep = s }

// HandleSQS is the Lambda entrypoint. It processes each message with at most
// cfg.MaxInFlight workers, honours context cancellation, and reports
// per-message failures via partial batch failures. It always returns a nil
// error: returning an error would redeliver the whole batch, which defeats
// partial failure reporting.
func (h *Handler) HandleSQS(ctx context.Context, event events.SQSEvent) (BatchResponse, error) {
	records := event.Records
	if len(records) == 0 {
		return BatchResponse{}, nil
	}

	workers := h.cfg.MaxInFlight
	if workers > len(records) {
		workers = len(records)
	}

	var (
		mu       sync.Mutex
		failures []BatchItemFailure
		wg       sync.WaitGroup
		jobs     = make(chan events.SQSMessage)
	)
	recordFailure := func(msg events.SQSMessage) {
		mu.Lock()
		failures = append(failures, BatchItemFailure{ItemIdentifier: msg.MessageId})
		mu.Unlock()
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for msg := range jobs {
				if err := ctx.Err(); err != nil {
					h.log.Warn("item_failed_cancelled", "msg_id", msg.MessageId, "error", err)
					recordFailure(msg)
					continue
				}
				res, err := h.processMessage(ctx, msg)
				if err != nil || res.Status == StatusFailure {
					h.log.Error("item_failed", "msg_id", msg.MessageId,
						"reason", res.Reason, "error", err)
					recordFailure(msg)
				}
			}
		}()
	}

	for _, msg := range records {
		jobs <- msg
	}
	close(jobs)
	wg.Wait()

	return BatchResponse{BatchItemFailures: failures}, nil
}

// processMessage wraps process with duplicate suppression keyed on the SQS
// message id.
func (h *Handler) processMessage(ctx context.Context, msg events.SQSMessage) (Result, error) {
	res, deduped, err := h.dedup.Do(ctx, msg.MessageId, func(ctx context.Context) (Result, error) {
		return h.process(ctx, msg)
	})
	if err != nil {
		return res, err
	}
	if deduped {
		h.log.Info("duplicate_suppressed", "msg_id", msg.MessageId,
			"status", res.Status, "reason", res.Reason)
	}
	return res, nil
}

// process executes the full policy pipeline for one message:
// parse -> classify -> resolve account/region/environment -> derive createdby
// -> describe resources -> merge plan -> (dry-run log | apply tags).
func (h *Handler) process(ctx context.Context, msg events.SQSMessage) (Result, error) {
	log := h.log.With("msg_id", msg.MessageId)

	ev, err := ParseCloudTrailEvent([]byte(msg.Body))
	if err != nil {
		return Result{Status: StatusFailure, Reason: "malformed-message"}, fmt.Errorf("parse: %w", err)
	}
	log = log.With("event_id", ev.EventID, "event_name", ev.EventName, "event_source", ev.EventSource)

	cls, err := Classify(ev)
	if err != nil {
		return Result{Status: StatusFailure, Reason: "classify-failed"}, err
	}
	if cls.Skip {
		log.Info("event_skipped", "reason", cls.Reason)
		return Result{Status: StatusSkip, Reason: cls.Reason}, nil
	}

	// The target account is the account the API call ran in (CloudTrail
	// userIdentity.accountId); the region is where the resource was created.
	account := ev.UserIdentity.AccountID
	region := ev.AWSRegion
	if account == "" {
		return Result{Status: StatusFailure, Reason: "missing-account"}, errors.New("event has no userIdentity.accountId")
	}
	if region == "" {
		return Result{Status: StatusFailure, Reason: "missing-region"}, errors.New("event has no awsRegion")
	}
	log = log.With("account", account, "region", region,
		"actor_arn", DeriveActorARN(ev.UserIdentity))

	env, ok := h.cfg.EnvAccountMap[account]
	if !ok {
		log.Warn("event_skipped", "reason", "unmapped-account",
			"detail", "no dev/qa/prod mapping configured for this account")
		return Result{Status: StatusSkip, Reason: "unmapped-account"}, nil
	}

	createdby, err := DeriveCreatedby(ev.UserIdentity)
	if err != nil {
		return Result{Status: StatusFailure, Reason: "invalid-identity"}, err
	}

	desired := map[string]string{}
	if slices.Contains(h.cfg.RequiredTags, CreatedByTagKey) {
		desired[CreatedByTagKey] = createdby
	}
	// environment is always enforced from the account mapping; it is not
	// optional via REQUIRED_TAGS.
	desired[EnvironmentTagKey] = env
	if slices.Contains(h.cfg.RequiredTags, ManagedByTagKey) {
		if h.cfg.ManagedByDefault != "" {
			desired[ManagedByTagKey] = h.cfg.ManagedByDefault
		} else {
			// No value can be invented: report the violation but keep
			// processing the rest of the policy.
			log.Warn("compliance_violation", "tag", ManagedByTagKey,
				"reason", "required tag missing and MANAGEDBY_DEFAULT is not configured")
		}
	}

	// Resolve a tagging client for the target account/region. Same-account
	// targets use the Lambda's own credentials; foreign accounts go through
	// the allowlisted cross-account role (enforced inside the factory).
	var (
		ec2     EC2Tagger
		rds     RDSTagger
		infos   []ResourceInfo
		missing []string
	)
	describe := func() error {
		var err error
		switch cls.Kind {
		case KindEC2Instance:
			if ec2 == nil {
				ec2, err = h.factory.EC2(ctx, account, region)
				if err != nil {
					return fmt.Errorf("ec2 client: %w", err)
				}
			}
			infos, missing, err = ec2.DescribeInstances(ctx, cls.IDs)
			return err
		case KindEBSVolume:
			if ec2 == nil {
				ec2, err = h.factory.EC2(ctx, account, region)
				if err != nil {
					return fmt.Errorf("ec2 client: %w", err)
				}
			}
			infos, missing, err = ec2.DescribeVolumes(ctx, cls.IDs)
			return err
		case KindRDSInstance:
			if rds == nil {
				rds, err = h.factory.RDS(ctx, account, region)
				if err != nil {
					return fmt.Errorf("rds client: %w", err)
				}
			}
			infos, missing, err = rds.DescribeDBInstances(ctx, cls.IDs)
			return err
		default:
			return fmt.Errorf("unsupported resource kind %q", cls.Kind)
		}
	}
	if err := WithRetry(ctx, h.sleep, h.cfg.MaxRetries, describe); err != nil {
		return Result{Status: StatusFailure, Reason: "describe-failed"}, err
	}

	for _, id := range missing {
		log.Warn("resource_missing", "resource", id,
			"detail", "resource no longer exists; nothing to tag")
	}
	if len(infos) == 0 {
		log.Info("event_skipped", "reason", "resources-missing")
		return Result{Status: StatusSkip, Reason: "resources-missing"}, nil
	}

	var writeErr error
	for _, info := range infos {
		if err := ctx.Err(); err != nil {
			return Result{Status: StatusFailure, Reason: "cancelled"}, err
		}
		resourceLog := log.With("resource", info.ID)

		if cls.Kind == KindEC2Instance && IsASGManaged(info.Tags) {
			resourceLog.Info("event_skipped", "reason", "asg-managed",
				"detail", "Auto Scaling group owns tagging for this instance")
			continue
		}

		add, conflicts := MergeTags(desired, info.Tags)
		for _, c := range conflicts {
			resourceLog.Warn("tag_conflict", "tag", c.Key,
				"existing", c.Existing, "desired", c.Desired,
				"action", "not-overwriting-existing-tag")
		}
		if len(add) == 0 {
			resourceLog.Info("no_changes", "reason", "all required tags already compliant")
			continue
		}

		if h.cfg.DryRun {
			resourceLog.Info("dry_run_plan", "tags_to_add", tagPairs(add), "conflicts", len(conflicts))
			continue
		}

		werr := WithRetry(ctx, h.sleep, h.cfg.MaxRetries, func() error {
			if cls.Kind == KindRDSInstance {
				return rds.AddRDSTags(ctx, info.ID, add)
			}
			return ec2.AddEC2Tags(ctx, info.ID, add)
		})
		if werr != nil {
			writeErr = errors.Join(writeErr, fmt.Errorf("tag %s: %w", info.ID, werr))
			resourceLog.Error("tag_write_failed", "error", werr)
			continue // keep trying the remaining resources; report failure at the end
		}
		resourceLog.Info("tagged", "tags_added", tagPairs(add))
	}
	if writeErr != nil {
		return Result{Status: StatusFailure, Reason: "tag-write-failed"}, writeErr
	}
	return Result{Status: StatusSuccess, Reason: "ok"}, nil
}

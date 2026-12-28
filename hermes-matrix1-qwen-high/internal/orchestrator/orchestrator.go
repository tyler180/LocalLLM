// Package orchestrator drives the per-batch pipeline: parse SQS messages,
// evaluate tag policy, remediate, and report partial batch failures with
// bounded concurrency and cancellation support.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/remediate"
	"github.com/example/tag-compliance-pipeline/internal/tags"

	lambdaevents "github.com/aws/aws-lambda-go/events"
)

// MaxConcurrency bounds parallel in-flight evaluations per batch.
const MaxConcurrency = 5

// Config tunes the orchestrator.
type Config struct {
	Policy     tags.Policy
	Remediator *remediate.Remediator
	Logger     *slog.Logger
	// MaxConcurrency overrides MaxConcurrency (tests use smaller values).
	MaxConcurrency int
}

// Outcome is the per-message result surfaced to SQS via partial batch failure
// reporting: a message is retried iff Retry is true.
type Outcome struct {
	MessageID string
	Retry     bool
	Err       error
	Findings  []tags.Finding
}

// Report is the full batch result.
type Report struct {
	Outcomes []Outcome
}

func (c Config) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

func (c Config) concurrency() int {
	if c.MaxConcurrency > 0 && c.MaxConcurrency < MaxConcurrency {
		return c.MaxConcurrency
	}
	return MaxConcurrency
}

// Orchestrator evaluates and remediates tags for SQS-delivered CloudTrail
// events. It is safe for concurrent use.
type Orchestrator struct {
	cfg Config
	// processed tracks eventIDs seen in this process to make duplicate
	// deliveries (at-least-once SQS semantics) idempotent. Guarded by mu.
	mu        sync.Mutex
	processed map[string]struct{}
}

func New(cfg Config) *Orchestrator {
	if cfg.Remediator == nil {
		cfg.Remediator = &remediate.Remediator{DryRun: true}
	}
	return &Orchestrator{cfg: cfg, processed: map[string]struct{}{}}
}

// SQSMessage is the minimal projection of an SQS record used here.
type SQSMessage struct {
	MessageID     string
	Body          string
	ReceiptHandle string
}

// FromSQSEvent adapts a lambda SQS event into batch inputs.
func FromSQSEvent(ev lambdaevents.SQSEvent) []SQSMessage {
	out := make([]SQSMessage, 0, len(ev.Records))
	for _, r := range ev.Records {
		out = append(out, SQSMessage{
			MessageID:     r.MessageId,
			Body:          r.Body,
			ReceiptHandle: r.ReceiptHandle,
		})
	}
	return out
}

// ProcessBatch runs the pipeline over all messages with bounded concurrency.
// It returns when every message is handled or ctx is cancelled. On
// cancellation, unprocessed messages are reported as retryable.
func (o *Orchestrator) ProcessBatch(ctx context.Context, msgs []SQSMessage) Report {
	log := o.cfg.logger()
	results := make([]Outcome, len(msgs))
	sem := make(chan struct{}, o.cfg.concurrency())
	var wg sync.WaitGroup

	for i, m := range msgs {
		select {
		case <-ctx.Done():
			// Mark everything remaining as retryable; SQS redelivers later.
			for j := i; j < len(msgs); j++ {
				results[j] = Outcome{MessageID: msgs[j].MessageID, Retry: true, Err: ctx.Err()}
			}
			log.Warn("batch cancelled; remaining messages marked retryable",
				"remaining", len(msgs)-i, "err", ctx.Err())
			wg.Wait()
			return Report{Outcomes: results}
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(idx int, m SQSMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			results[idx] = o.processMessage(ctx, log, m)
		}(i, m)
	}
	wg.Wait()
	return Report{Outcomes: results}
}

// ToBatchItemFailures converts retryable outcomes into the SQS partial-batch
// failure shape expected by the Lambda event source mapping.
func (r Report) ToBatchItemFailures() []lambdaevents.SQSBatchItemFailure {
	var fails []lambdaevents.SQSBatchItemFailure
	for _, o := range r.Outcomes {
		if o.Retry {
			fails = append(fails, lambdaevents.SQSBatchItemFailure{ItemIdentifier: o.MessageID})
		}
	}
	return fails
}

func (o *Orchestrator) processMessage(ctx context.Context, log *slog.Logger, m SQSMessage) Outcome {
	out := Outcome{MessageID: m.MessageID}

	parsed, err := events.ParseMessage([]byte(m.Body))
	if err != nil {
		// Malformed messages never succeed on retry. Acknowledge them so a
		// poison message cannot loop; operators detect via the error-level log
		// and the DLQ depth alarm after manual redrive analysis.
		log.Error("malformed message; acknowledging to avoid poison-loop",
			"messageId", m.MessageID, "err", err)
		return out
	}

	evaluator := tags.NewEvaluator(o.cfg.Policy)

	for _, ev := range parsed {
		if ctx.Err() != nil {
			out.Retry, out.Err = true, ctx.Err()
			return out
		}
		if !ev.Supported() {
			continue
		}
		// Claim the eventID atomically before doing any work. At-least-once
		// SQS delivery can hand the same event to concurrent goroutines or
		// invocations; the first claimer wins and the rest are treated as
		// duplicates. If processing fails transiently the claim is released
		// so a redelivery can retry.
		if !o.claimEvent(ev.EventID) {
			log.Info("duplicate event; skipping",
				"eventID", ev.EventID, "messageId", m.MessageID)
			continue
		}

		targets, terr := events.ExtractTargets(ev)
		if terr != nil {
			// Extraction failure is deterministic; retrying will not help.
			log.Error("event extraction failed; acknowledging",
				"eventID", ev.EventID, "err", terr)
			o.finalizeEvent(ev.EventID)
			continue
		}

		for _, t := range targets {
			findings, mutations, perr := evaluator.Evaluate(t, nil)
			tags.SortFindings(findings)
			for _, f := range findings {
				flog := log.With("resource", f.ResourceID, "resourceType", string(f.ResourceType))
				switch f.Severity {
				case tags.SeverityConflict:
					flog.Warn("tag conflict; existing value preserved",
						"tag", f.Tag, "existing", f.Existing,
						"expected", f.Expected, "detail", f.Detail)
				case tags.SeverityViolation:
					flog.Warn("tag violation",
						"tag", f.Tag, "expected", f.Expected, "detail", f.Detail)
				case tags.SeveritySkipped:
					flog.Info("resource skipped", "detail", f.Detail)
				default:
					flog.Debug("tag compliant", "tag", f.Tag)
				}
			}
			out.Findings = append(out.Findings, findings...)

			if perr != nil {
				// Policy rejection (e.g. role not allowlisted) is deterministic.
				log.Error("policy evaluation failed; acknowledging",
					"eventID", ev.EventID, "resource", t.ID, "err", perr)
				o.finalizeEvent(ev.EventID)
				continue
			}

			applyErr := o.apply(ctx, t, mutations)
			if applyErr != nil {
				if errors.Is(applyErr, remediate.ErrResourceNotFound) {
					// Resource vanished (e.g. rapid scale-in); deterministic.
					log.Warn("resource not found; acknowledging",
						"resource", t.ID, "err", applyErr)
					o.finalizeEvent(ev.EventID)
					continue
				}
				if ctx.Err() != nil {
					out.Retry, out.Err = true, ctx.Err()
					return out
				}
				// Transient (throttling, 5xx, network): release the claim so a
				// redelivery can retry, then report the message as a failure.
				log.Error("remediation failed; will retry",
					"resource", t.ID, "err", applyErr)
				o.releaseEvent(ev.EventID)
				out.Retry, out.Err = true, applyErr
				return out
			}
		}
		o.finalizeEvent(ev.EventID)
	}
	return out
}

func (o *Orchestrator) apply(ctx context.Context, t events.Target, mutations map[string]string) error {
	if len(mutations) == 0 {
		return nil
	}
	res, err := o.cfg.Remediator.Apply(ctx, t, mutations)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(res.TagsWritten)
	o.cfg.logger().Info("tags applied",
		"resource", res.ResourceID, "dryRun", res.DryRun, "tags", string(b))
	return nil
}

// claimEvent atomically reserves an eventID for processing. It returns false
// if the event is already claimed or completed, which is how concurrent
// duplicate deliveries are collapsed. An empty eventID is never deduplicated.
func (o *Orchestrator) claimEvent(eventID string) bool {
	if eventID == "" {
		return true
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.processed[eventID]; exists {
		return false
	}
	o.processed[eventID] = struct{}{}
	return true
}

// finalizeEvent marks a claimed event as durably handled. (The in-memory
// record already blocks duplicates; this exists for symmetry and future
// persistence, e.g. a DynamoDB idempotency table.)
func (o *Orchestrator) finalizeEvent(eventID string) {
	// No-op beyond the claim: the claim itself already blocks duplicates.
	_ = eventID
}

// releaseEvent drops a claim after a transient failure so SQS redelivery can
// reprocess the event.
func (o *Orchestrator) releaseEvent(eventID string) {
	if eventID == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.processed, eventID)
}

// Summary renders a compact human-readable batch summary for logs.
func (r Report) Summary() string {
	retry, ack := 0, 0
	kinds := map[string]int{}
	for _, o := range r.Outcomes {
		if o.Retry {
			retry++
		} else {
			ack++
		}
		for _, f := range o.Findings {
			kinds[string(f.Severity)]++
		}
	}
	keys := make([]string, 0, len(kinds))
	for k := range kinds {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	summary := fmt.Sprintf("batch: acked=%d retry=%d", ack, retry)
	for _, k := range keys {
		summary += fmt.Sprintf(" %s=%d", k, kinds[k])
	}
	return summary
}

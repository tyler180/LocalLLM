// Package pipeline implements the SQS batch processing: bounded
// concurrency, duplicate-delivery deduplication, retry classification,
// cancellation, structured logging and partial batch failure reporting.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/example/tag-compliance/internal/clients"
	"github.com/example/tag-compliance/internal/event"
	"github.com/example/tag-compliance/internal/policy"
)

// Message is the SDK-free view of an SQS message.
type Message struct {
	MessageID     string
	ReceiptHandle string
	Body          string
}

// Failure is one batch item failure for the SQS ReportBatchItemFailures
// response. Only transient and permanent errors are reported; acked
// (ok/gone) messages are not.
type Failure struct {
	MessageID string
	Kind      policy.ClassKind
	Reason    string
}

// Deps wires the processor to its collaborators.
type Deps struct {
	Cfg     *policy.Config
	Factory clients.Factory
	Log     *slog.Logger
}

// Processor handles SQS batches. It is safe for concurrent use.
type Processor struct {
	deps    Deps
	dedup   sync.Map // eventID -> *inflight
	sem     chan struct{}
	onceSem sync.Once
}

type inflight struct {
	done    chan struct{}
	outcome Outcome
}

// Outcome is the per-message result of processing one event.
type Outcome struct {
	EventID      string
	ResourceType string
	ResourceIDs  []string
	Applied      map[string]string // tags that were (or would be) applied
	Conflicts    []policy.Conflict
	Skipped      bool
	SkipCause    string
	Err          error
}

// New builds a Processor. Max concurrency comes from cfg.MaxConcurrency
// (default 5); the semaphore is created lazily on first use.
func New(deps Deps) *Processor {
	return &Processor{deps: deps}
}

func (p *Processor) semaphore() chan struct{} {
	p.onceSem.Do(func() {
		n := p.deps.Cfg.MaxConcurrency
		if n < 1 {
			n = policy.DefaultMaxConcurrency
		}
		p.sem = make(chan struct{}, n)
	})
	return p.sem
}

// ProcessBatch processes every message, bounded to Cfg.MaxConcurrency in
// flight, honoring context cancellation. It returns the batch item failures
// (transient + permanent); messages that were acked (success, intentional
// skip, or missing resource) are not included.
func (p *Processor) ProcessBatch(ctx context.Context, msgs []Message) []Failure {
	results := make([]Outcome, len(msgs))
	var wg sync.WaitGroup
	for i := range msgs {
		// Cancellation: once ctx is done, stop launching work and report
		// everything not yet processed as transient so SQS redelivers it.
		if ctx.Err() != nil {
			results[i] = Outcome{Err: ctx.Err()}
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case p.semaphore() <- struct{}{}:
				defer func() { <-p.semaphore() }()
			case <-ctx.Done():
				results[i] = Outcome{Err: ctx.Err()}
				return
			}
			results[i] = p.ProcessMessage(ctx, msgs[i])
		}(i)
	}
	wg.Wait()

	var failures []Failure
	for i, out := range results {
		kind := policy.ClassOK
		if out.Err != nil {
			kind = policy.ClassifyError(out.Err)
		}
		switch kind {
		case policy.ClassTransient, policy.ClassPermanent:
			failures = append(failures, Failure{
				MessageID: msgs[i].MessageID,
				Kind:      kind,
				Reason:    errReason(out.Err),
			})
		}
	}
	return failures
}

// ProcessMessage handles a single SQS message. Duplicate deliveries of the
// same CloudTrail eventID are deduplicated: concurrent duplicates join the
// in-flight computation instead of racing to tag the same resource, and later
// duplicates reuse the cached outcome. Tag application itself is also
// idempotent (CreateTags/AddTagsToResource upsert), so at-least-once
// redelivery is safe.
func (p *Processor) ProcessMessage(ctx context.Context, msg Message) Outcome {
	ev, err := event.Parse([]byte(msg.Body))
	if err != nil {
		p.log().Warn("malformed message",
			"message_id", msg.MessageID, "err", err)
		return Outcome{Err: fmt.Errorf("malformed event: %w", err)}
	}
	if ev.EventID == "" {
		ev.EventID = msg.MessageID
	}

	// Singleflight on eventID: concurrent duplicate deliveries share one
	// computation.
	key := ev.AccountID + "|" + ev.EventID
	if existing, ok := p.dedup.Load(key); ok {
		flight := existing.(*inflight)
		select {
		case <-flight.done:
			out := flight.outcome
			p.log().Info("duplicate delivery, reused in-flight/cached outcome",
				"message_id", msg.MessageID, "event_id", ev.EventID)
			return out
		case <-ctx.Done():
			return Outcome{Err: ctx.Err()}
		}
	}
	flight := &inflight{done: make(chan struct{})}
	actual, loaded := p.dedup.LoadOrStore(key, flight)
	if loaded {
		// Lost the race: another goroutine is computing this event.
		flight = actual.(*inflight)
		select {
		case <-flight.done:
			return flight.outcome
		case <-ctx.Done():
			return Outcome{Err: ctx.Err()}
		}
	}
	out := p.processEvent(ctx, msg, ev)
	flight.outcome = out
	close(flight.done)
	// Keep the cached outcome for the lifetime of the Lambda container so
	// redelivered duplicates within the same execution environment are free.
	// Entries are bounded by container lifetime; cross-invocation duplicates
	// are absorbed by idempotent tagging.
	return out
}

func (p *Processor) processEvent(ctx context.Context, msg Message, ev *event.Event) Outcome {
	log := p.log().With("event_id", ev.EventID, "event_name", ev.EventName,
		"account_id", ev.AccountID, "region", ev.Region)

	if ev.ResourceType == "" || len(ev.ResourceIDs) == 0 {
		// Either an event type we do not govern, or the create call failed /
		// returned no resource. Nothing to tag; ack.
		log.Info("no governed resources in event, skipping",
			"event_name", ev.EventName)
		return Outcome{EventID: ev.EventID, Skipped: true, SkipCause: "no-resources"}
	}

	desired, err := p.deps.Cfg.DesiredTags(ev)
	if err != nil {
		var unattr *policy.UnattributableError
		if errors.As(err, &unattr) {
			// Cannot attribute the caller (AWS service principal): skip,
			// retrying will not help.
			log.Warn("unattributable caller, skipping", "err", err)
			return Outcome{EventID: ev.EventID, Skipped: true, SkipCause: "unattributable"}
		}
		log.Error("desired tags unresolved", "err", err)
		return Outcome{EventID: ev.EventID, Err: err}
	}

	client, err := p.deps.Factory.For(ctx, ev.AccountID, ev.Region, ev.ResourceType)
	if err != nil {
		log.Error("client unavailable", "err", err)
		return Outcome{EventID: ev.EventID, ResourceType: ev.ResourceType, Err: err}
	}

	tgt := clients.Target{
		AccountID:    ev.AccountID,
		Region:       ev.Region,
		ResourceType: ev.ResourceType,
		ResourceIDs:  ev.ResourceIDs,
	}
	existing, err := client.ReadTags(ctx, tgt)
	if err != nil {
		if policy.ClassifyError(err) == policy.ClassGone {
			log.Warn("resource no longer exists, acking", "err", err)
			return Outcome{EventID: ev.EventID, ResourceType: ev.ResourceType, Skipped: true, SkipCause: "resource-gone"}
		}
		log.Error("read tags failed", "err", err)
		return Outcome{EventID: ev.EventID, ResourceType: ev.ResourceType, Err: err}
	}

	out := Outcome{EventID: ev.EventID, ResourceType: ev.ResourceType, ResourceIDs: ev.ResourceIDs, Applied: map[string]string{}}
	// Group resources by identical tag plan so one API call can cover many
	// resources, while skipped (e.g. autoscaling-managed) instances are never
	// included in a batched call.
	type group struct {
		ids  []string
		tags map[string]string
	}
	var groups []group
	for _, id := range ev.ResourceIDs {
		plan := policy.Plan(id, desired, existing[id])
		for _, c := range plan.Conflicts {
			// Report conflicts; never overwrite existing valid tags.
			log.Error("tag conflict, preserving existing value",
				"resource_id", id, "key", c.Key,
				"existing", c.Existing, "desired", c.Desired)
			out.Conflicts = append(out.Conflicts, c)
		}
		if plan.Skipped {
			if plan.SkipCause == "autoscaling" {
				log.Info("skipping autoscaling-managed resource",
					"resource_id", id, "cause", plan.SkipCause)
				out.Skipped = true
				out.SkipCause = "autoscaling"
			} else {
				log.Info("resource already compliant", "resource_id", id)
			}
			continue
		}
		for k, v := range plan.Add {
			out.Applied[k] = v
		}
		groups = append(groups, group{ids: []string{id}, tags: plan.Add})
	}
	// Merge groups with identical tag sets into single API calls.
	var merged []group
	for _, g := range groups {
		found := false
		for i := range merged {
			if sameTags(merged[i].tags, g.tags) {
				merged[i].ids = append(merged[i].ids, g.ids...)
				found = true
				break
			}
		}
		if !found {
			merged = append(merged, g)
		}
	}

	if len(out.Applied) == 0 {
		out.Skipped, out.SkipCause = true, "already-compliant"
		log.Info("nothing to apply", "resources", len(ev.ResourceIDs), "dry_run", p.deps.Cfg.DryRun)
		return out
	}

	if p.deps.Cfg.DryRun {
		log.Info("dry-run: would apply tags",
			"resources", ev.ResourceIDs, "tags", out.Applied)
		return out
	}

	for _, g := range merged {
		tgt.ResourceIDs = g.ids
		if err := client.AddTags(ctx, tgt, g.tags); err != nil {
			if policy.ClassifyError(err) == policy.ClassGone {
				log.Warn("resource disappeared before tagging, acking", "err", err)
				return Outcome{EventID: ev.EventID, ResourceType: ev.ResourceType, Skipped: true, SkipCause: "resource-gone"}
			}
			log.Error("apply tags failed", "err", err, "resources", g.ids, "tags", g.tags)
			return Outcome{EventID: ev.EventID, ResourceType: ev.ResourceType, ResourceIDs: ev.ResourceIDs, Applied: out.Applied, Conflicts: out.Conflicts, Err: err}
		}
	}
	log.Info("tags applied",
		"resources", ev.ResourceIDs, "tags", out.Applied,
		"conflicts", len(out.Conflicts), "dry_run", false)
	return out
}

func sameTags(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func (p *Processor) log() *slog.Logger {
	if p.deps.Log != nil {
		return p.deps.Log
	}
	return slog.Default()
}

func errReason(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

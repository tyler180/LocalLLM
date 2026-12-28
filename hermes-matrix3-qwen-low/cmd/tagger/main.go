// Command tagger is the AWS Lambda entry point. It consumes SQS messages
// (EventBridge CloudTrail rule -> SQS), enforces tag policy via internal/tagger,
// and reports per-message partial batch failures back to SQS.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagpipeline/internal/awsapi"
	ctevents "tagpipeline/internal/events"
	"tagpipeline/internal/policy"
	"tagpipeline/internal/tagger"
)

// eventCache remembers successfully processed CloudTrail event IDs so
// redelivered messages (SQS is at-least-once, and EventBridge may deliver the
// same event more than once) are skipped without re-calling AWS. Keyed by
// EventID rather than SQS MessageID on purpose: a failed message is redelivered
// with the same MessageID, so keying on MessageID would silently swallow it.
// Cross-instance duplicates are additionally harmless because tagging is
// idempotent (already-correct tags are not rewritten).
type eventCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	maxSize  int
	seen     map[string]time.Time
	inflight map[string]bool
}

func newEventCache(ttl time.Duration, maxSize int) *eventCache {
	return &eventCache{ttl: ttl, maxSize: maxSize, seen: map[string]time.Time{}, inflight: map[string]bool{}}
}

// seenRecently returns true if id was recorded within the TTL window.
func (c *eventCache) seenRecently(id string) bool {
	if id == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[id] {
		return true
	}
	t, ok := c.seen[id]
	return ok && time.Since(t) < c.ttl
}

// reserve atomically claims id for processing. It returns false if the id is
// already processed or currently being processed by a concurrent invocation,
// which makes duplicate deliveries collapse to a single processing even when
// they arrive in parallel.
func (c *eventCache) reserve(id string) bool {
	if id == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[id] {
		return false
	}
	if t, ok := c.seen[id]; ok && time.Since(t) < c.ttl {
		return false
	}
	c.inflight[id] = true
	return true
}

// commit marks id as successfully processed and releases the reservation.
func (c *eventCache) commit(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, id)
	now := time.Now()
	c.seen[id] = now
	if len(c.seen) > c.maxSize {
		for k, t := range c.seen {
			if now.Sub(t) >= c.ttl {
				delete(c.seen, k)
			}
		}
		if len(c.seen) > c.maxSize {
			c.seen = map[string]time.Time{}
		}
	}
}

// release drops a reservation without marking success (failed message), so it
// stays redeliverable.
func (c *eventCache) release(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, id)
}

var processed = newEventCache(15*time.Minute, 5000)

func logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, nil))
}

// config holds pipeline configuration read from the environment.
type config struct {
	PipelineAccount string
	AccountEnv      map[string]string
	Roles           map[string]string
	ManagedBy       string
	DryRun          bool
	MaxConcurrency  int
}

// loadConfig reads configuration from environment variables.
func loadConfig() (config, error) {
	c := config{
		PipelineAccount: os.Getenv("PIPELINE_ACCOUNT"),
		ManagedBy:       os.Getenv("MANAGED_BY"),
		DryRun:          true, // dry-run by default; explicit opt-out required
		MaxConcurrency:  5,
		AccountEnv:      map[string]string{},
		Roles:           map[string]string{},
	}
	if v := os.Getenv("DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("invalid DRY_RUN %q", v)
		}
		c.DryRun = b
	}
	if v := os.Getenv("MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 5 {
			return c, fmt.Errorf("MAX_CONCURRENCY must be 1..5, got %q", v)
		}
		c.MaxConcurrency = n
	}
	for _, pair := range strings.Split(os.Getenv("ACCOUNT_ENV_MAP"), ",") {
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			return c, fmt.Errorf("bad ACCOUNT_ENV_MAP entry %q", pair)
		}
		c.AccountEnv[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
	}
	for _, pair := range strings.Split(os.Getenv("ROLE_ALLOWLIST"), ",") {
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			return c, fmt.Errorf("bad ROLE_ALLOWLIST entry %q", pair)
		}
		c.Roles[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
	}
	if c.ManagedBy == "" {
		return c, errors.New("MANAGED_BY is required")
	}
	return c, nil
}

// buildTagger wires the real AWS-backed pipeline. Overridable in tests.
var buildTagger = func(cfg config) (*tagger.Tagger, error) {
	provider := awsapi.NewCredentialProvider(cfg.PipelineAccount, func(acct string) (string, bool) {
		r, ok := cfg.Roles[acct]
		return r, ok
	})
	ec2Tagger := awsapi.NewEC2Tagger(provider)
	rdsTagger := awsapi.NewRDSTagger(provider)
	return tagger.New(tagger.Options{
		Policy: policy.Config{
			AccountEnvironment: cfg.AccountEnv,
			ManagedBy:          cfg.ManagedBy,
			DryRun:             cfg.DryRun,
		},
		Handlers: map[string]tagger.ResourceTagger{
			"ec2:instance":   ec2Tagger,
			"ec2:volume":     ec2Tagger,
			"rds:dbinstance": rdsTagger,
		},
		Resolver: &tagger.AllowlistResolver{
			PipelineAccount: cfg.PipelineAccount,
			Roles:           cfg.Roles,
		},
		MaxConcurrency: cfg.MaxConcurrency,
		DryRun:         cfg.DryRun,
		Logger:         logger(),
	})
}

// Handler processes one SQS batch. Separated from main for testability.
func Handler(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	log := logger()
	cfg, err := loadConfig()
	if err != nil {
		log.Error("config error; failing whole batch", "err", err)
		return batchFailure(sqsEvent), nil
	}
	t, err := buildTagger(cfg)
	if err != nil {
		log.Error("tagger init error; failing whole batch", "err", err)
		return batchFailure(sqsEvent), nil
	}

	// Dedupe pass: skip events already processed successfully in this
	// execution environment (and duplicates within the batch itself).
	var messages []tagger.SQSMessage
	eventIDs := map[string]string{} // messageID -> eventID
	inBatch := map[string]bool{}
	var deduped int
	for _, r := range sqsEvent.Records {
		p, err := ctevents.FromSQSBody(r.MessageId, r.Body)
		if err != nil {
			// Malformed: pass through to the tagger so it is reported as a
			// batch failure and eventually lands on the DLQ.
			messages = append(messages, tagger.SQSMessage{MessageID: r.MessageId, Body: r.Body})
			continue
		}
		if !processed.reserve(p.EventID) || inBatch[p.EventID] {
			deduped++
			log.Info("skipping duplicate event", "message_id", r.MessageId, "event_id", p.EventID)
			continue
		}
		inBatch[p.EventID] = true
		eventIDs[r.MessageId] = p.EventID
		messages = append(messages, tagger.SQSMessage{MessageID: r.MessageId, Body: r.Body})
	}
	if len(messages) == 0 {
		return events.SQSEventResponse{}, nil
	}

	result := t.Process(ctx, messages)
	var resp events.SQSEventResponse
	failed := map[string]bool{}
	for _, id := range result.FailedIDs {
		failed[id] = true
		resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: id})
	}
	// Commit successful reservations; release failed ones so they remain
	// redeliverable.
	for _, mr := range result.Results {
		eid, ok := eventIDs[mr.MessageID]
		if !ok {
			continue
		}
		if failed[mr.MessageID] {
			processed.release(eid)
		} else {
			processed.commit(eid)
		}
	}
	// Malformed messages passed through without an eventID; nothing to release.
	log.Info("batch processed", "total", len(sqsEvent.Records), "processed", len(messages),
		"duplicates_skipped", deduped, "failed", len(resp.BatchItemFailures), "dry_run", cfg.DryRun)
	return resp, nil
}

func batchFailure(e events.SQSEvent) events.SQSEventResponse {
	var resp events.SQSEventResponse
	for _, r := range e.Records {
		resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: r.MessageId})
	}
	return resp
}

func main() {
	lambda.Start(Handler)
}

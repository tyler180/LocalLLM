package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"tagcompliance/internal/config"
	"tagcompliance/internal/eventparse"
	"tagcompliance/internal/tagger"
)

// ResourceClient abstracts EC2/RDS tag reads/writes so tests run offline.
type ResourceClient interface {
	GetTags(ctx context.Context, resourceType, id string) (map[string]string, error)
	ApplyTags(ctx context.Context, resourceType, id string, tags map[string]string) error
}

// ClientFactory builds (or returns a cached) client for an account+region
// after validating the allowlisted cross-account role. Returning an error
// for a non-allowlisted account fails only that record.
type ClientFactory func(ctx context.Context, accountID, region string) (ResourceClient, error)

type SQSRecord struct {
	MessageID     string `json:"messageId"`
	ReceiptHandle string `json:"receiptHandle"`
	Body          string `json:"body"`
}

type SQSEvent struct {
	Records []SQSRecord `json:"Records"`
}

type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

type BatchResponse struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}

type Handler struct {
	Cfg         config.Config
	Factory     ClientFactory
	Logger      *slog.Logger
	MaxAttempts int
	Backoff     time.Duration
	// Sleep injectable for tests; nil uses time.Sleep.
	Sleep func(time.Duration)
	// Now injectable not needed.
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func (h *Handler) Handle(ctx context.Context, ev SQSEvent) (BatchResponse, error) {
	if h.Cfg.DryRun {
		h.log().Info("dry-run enabled", "dry_run", true)
	}
	seen := map[string]struct{}{}
	type result struct {
		failed bool
	}
	results := make([]bool, len(ev.Records)) // failed?
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5) // bounded concurrency: 5
	for i, rec := range ev.Records {
		i, rec := i, rec
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				results[i] = true
				mu.Unlock()
				return
			}
			if err := h.processOne(ctx, rec, seen, &mu); err != nil {
				h.log().Error("record failed", "message_id", rec.MessageID, "error", err)
				mu.Lock()
				results[i] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		// Still return partial failures; caller/Lambda runtime will retry batch.
		h.log().Warn("context done during batch", "error", err)
	}
	var failures []BatchItemFailure
	for i, failed := range results {
		if failed {
			failures = append(failures, BatchItemFailure{ItemIdentifier: ev.Records[i].MessageID})
		}
	}
	if failures == nil {
		failures = []BatchItemFailure{}
	}
	return BatchResponse{BatchItemFailures: failures}, nil
}

func (h *Handler) processOne(ctx context.Context, rec SQSRecord, seen map[string]struct{}, mu *sync.Mutex) error {
	ev, err := eventparse.Parse([]byte(rec.Body))
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if ev.EventID != "" {
		mu.Lock()
		if _, dup := seen[ev.EventID]; dup {
			mu.Unlock()
			h.log().Info("duplicate event skipped", "event_id", ev.EventID, "message_id", rec.MessageID)
			return nil
		}
		seen[ev.EventID] = struct{}{}
		mu.Unlock()
	}
	env, ok := h.Cfg.AccountEnv[ev.AccountID]
	if !ok {
		return fmt.Errorf("account %s has no environment mapping", ev.AccountID)
	}
	if _, ok := h.Cfg.CrossAccountRole[ev.AccountID]; !ok {
		return fmt.Errorf("account %s has no allowlisted cross-account role", ev.AccountID)
	}
	if ev.Caller == "" {
		return fmt.Errorf("cannot derive createdby from caller")
	}
	client, err := h.Factory(ctx, ev.AccountID, ev.AWSRegion)
	if err != nil {
		return fmt.Errorf("client factory: %w", err)
	}
	desired := tagger.Desired(env, h.Cfg.ManagedBy, ev.Caller)
	for _, id := range ev.ResourceIDs {
		if err := h.processResource(ctx, client, ev, id, desired); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) processResource(ctx context.Context, client ResourceClient, ev eventparse.Event, id string, desired map[string]string) error {
	var existing map[string]string
	err := h.withRetry(ctx, "get-tags", func() error {
		var e error
		existing, e = client.GetTags(ctx, ev.ResourceType, id)
		return e
	})
	if err != nil {
		return err
	}
	if tagger.IsASGTag(existing) {
		h.log().Info("skipping Auto Scaling managed resource", "resource_id", id, "resource_type", ev.ResourceType)
		return nil
	}
	toApply, conflicts := tagger.Plan(existing, desired)
	for _, c := range conflicts {
		h.log().Warn("tag conflict preserved existing", "resource_id", id, "key", c.Key, "existing", c.Existing, "desired", c.Desired)
	}
	if len(toApply) == 0 {
		h.log().Info("tags already compliant", "resource_id", id)
		return nil
	}
	if h.Cfg.DryRun {
		h.log().Info("dry-run would apply tags", "resource_id", id, "tags", toApply)
		return nil
	}
	return h.withRetry(ctx, "apply-tags", func() error {
		return client.ApplyTags(ctx, ev.ResourceType, id, toApply)
	})
}

func (h *Handler) withRetry(ctx context.Context, op string, fn func() error) error {
	attempts := h.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	backoff := h.Backoff
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(); err != nil {
			lastErr = err
			if !isRetryable(err) || attempt == attempts {
				return err
			}
			d := backoff * time.Duration(1<<(attempt-1))
			// jitter up to 25%
			d = d + time.Duration(rand.Int63n(int64(d/4)+1))
			h.log().Warn("retryable error, backing off", "op", op, "attempt", attempt, "backoff", d, "error", err)
			if h.Sleep != nil {
				h.Sleep(d)
			} else {
				t := time.NewTimer(d)
				select {
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				case <-t.C:
				}
			}
			continue
		}
		return nil
	}
	return lastErr
}

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"throttl", "requestlimitexceeded", "toomanyrequests", "serviceunavailable", "requesttimeout", "internalerror", "requestlimit"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// Marshal helper for tests / Lambda response.
func MarshalBatch(r BatchResponse) ([]byte, error) {
	return json.Marshal(r)
}

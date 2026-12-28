// Command lambda is the AWS Lambda entrypoint. It consumes SQS batches
// delivered from EventBridge (CloudTrail rule -> SQS), processes each message
// through the tag compliance engine with bounded concurrency, and reports
// per-message failures using partial batch item failures so only failed
// messages are retried.
//
// Retry semantics:
//   - Malformed / unsupported / unmapped-account messages: consumed (no
//     failure reported). They are logged at error/warn level and would only
//     reach the DLQ if the queue redrive policy routes them there manually.
//   - Transient failures (throttling, 5xx, network): reported as batch item
//     failures; SQS redelivers with its backoff until maxReceiveCount, then
//     the message lands on the DLQ.
//   - Cancellation (Lambda shutdown / timeout): in-flight messages finish or
//     abort; unprocessed messages are reported as failures so they are
//     redelivered on the next invocation.
package main

import (
	"context"
	"log/slog"
	"os"
	"sync"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"

	"github.com/example/tag-compliance-pipeline/internal/aws"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/dedup"
	"github.com/example/tag-compliance-pipeline/internal/processor"
)

func main() {
	log := newLogger()

	cfg, err := config.LoadFromEnv()
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	provider := aws.NewSDKSessionProvider(aws.RoleConfig{
		AccountRoles:        cfg.AccountRoles,
		AllowedRolePatterns: cfg.AllowedRolePatterns,
		SessionName:         cfg.AssumeRoleSession,
		ExternalID:          cfg.AssumeRoleExternalID,
	})

	// One lister/tagger pair shared across the whole invocation. The EC2 and
	// RDS implementations both satisfy the narrow interfaces; the engine picks
	// by service at apply time via the composite below.
	lister := &compositeLister{
		ec2: aws.NewEC2Lister(provider),
		rds: aws.NewRDSLister(provider),
	}
	tagger := &compositeTagger{
		ec2: aws.NewEC2Tagger(provider),
		rds: aws.NewRDSAddTagger(provider),
	}

	cache := dedup.New(cfg.DedupTTL, cfg.DedupMaxEntries, nil)
	engine := processor.New(cfg, lister, tagger, cache, processor.Options{Logger: log})

	log.Info("lambda starting",
		"dry_run", cfg.DryRun,
		"max_concurrency", cfg.MaxConcurrency,
		"account_environments", len(cfg.AccountEnvironments),
		"cross_account_roles", len(cfg.AccountRoles),
		"dedup_ttl_seconds", int(cfg.DedupTTL.Seconds()),
	)

	lambda.Start(func(ctx context.Context, batch batchRequest) (batchResponse, error) {
		return handleBatch(ctx, log, engine, cfg, batch)
	})
}

func newLogger() *slog.Logger {
	// Structured JSON logs for CloudWatch Logs Insights queries.
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
}

// batchRequest and batchResponse mirror the SQS event shapes we consume and
// produce (partial batch item failures). Defined locally so the package has
// no dependency on a specific Lambda events module version at the call site.
type batchRequest struct {
	Records []record `json:"Records"`
}

type record struct {
	MessageID     string `json:"messageId"`
	ReceiptHandle string `json:"receiptHandle"`
	Body          string `json:"body"`
	Attributes    map[string]string
}

type batchResponse struct {
	BatchItemFailures []itemFailure `json:"batchItemFailures"`
}

type itemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

func handleBatch(ctx context.Context, log *slog.Logger, engine *processor.Engine, cfg config.Config, req batchRequest) (batchResponse, error) {
	var resp batchResponse
	if len(req.Records) == 0 {
		return resp, nil
	}

	requestID := ""
	if invocation, ok := lambdacontext.FromContext(ctx); ok && invocation != nil {
		requestID = invocation.AwsRequestID
	}
	log.Info("batch received",
		"request_id", requestID,
		"messages", len(req.Records),
	)

	// Bound concurrency: at most cfg.MaxConcurrency messages in flight.
	sem := make(chan struct{}, cfg.MaxConcurrency)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, rec := range req.Records {
		// Respect cancellation: stop accepting new work once the invocation
		// context is done; the remaining messages are reported as failures so
		// SQS redelivers them.
		if ctx.Err() != nil {
			mu.Lock()
			resp.BatchItemFailures = append(resp.BatchItemFailures, itemFailure{ItemIdentifier: rec.MessageID})
			mu.Unlock()
			continue
		}

		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			mu.Lock()
			resp.BatchItemFailures = append(resp.BatchItemFailures, itemFailure{ItemIdentifier: rec.MessageID})
			mu.Unlock()
			continue
		}

		wg.Add(1)
		go func(rec record) {
			defer wg.Done()
			defer func() { <-sem }()

			result, retry := engine.Handle(ctx, []byte(rec.Body))
			log.Info("message processed",
				"message_id", rec.MessageID,
				"summary", processor.Summary(result),
				"retry", retry,
			)
			if retry {
				mu.Lock()
				resp.BatchItemFailures = append(resp.BatchItemFailures, itemFailure{ItemIdentifier: rec.MessageID})
				mu.Unlock()
			}
		}(rec)
	}

	wg.Wait()
	return resp, nil
}

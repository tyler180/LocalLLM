// Command lambda is the SQS-triggered AWS Lambda entrypoint. It consumes
// EventBridge-wrapped CloudTrail events from SQS and enforces the tag
// compliance policy via internal/pipeline.
//
// SQS event source mapping is configured with
// FunctionResponseTypes=["PartialBatchItemFailures"], so only messages that
// fail with a retryable error are returned as batch item failures and
// redelivered; everything else (success, skip, duplicate, permanent failure)
// is acked by removing the message from the queue.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	sqsevents "github.com/aws/aws-lambda-go/events"
	awslambda "github.com/aws/aws-lambda-go/lambda"

	"github.com/example/tag-compliance-pipeline/internal/errs"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
	"github.com/example/tag-compliance-pipeline/internal/policy"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// configFromEnv builds the deployed policy from environment variables.
//
//	TAG_ENVIRONMENT_MAP     comma-separated account=environment pairs,
//	                        e.g. "111111111111=dev,222222222222=prod"
//	TAG_MANAGEDBY_VALUE     value for the mandatory managedby tag
//	TAG_HOME_ACCOUNT        account the Lambda runs in (uses own credentials)
//	TAG_CROSS_ACCOUNT_ROLE  role ARN template with %s for account ID
//	TAG_CROSS_ACCOUNT_ROLES optional per-account overrides, "acct=arn,..."
//	TAG_ALLOWED_ACCOUNTS     comma-separated allowlist of foreign accounts
//	TAG_EXTERNAL_ID          external ID for assumed roles
//	TAG_DRY_RUN              "true" (default) or "false"
//	TAG_MAX_CONCURRENCY      in-flight tagging bound (default 5)
func configFromEnv() (*policy.Config, string, bool, int, error) {
	cfg := &policy.Config{
		EnvironmentByAccount:  map[string]string{},
		AllowedEnvironments:   policy.DefaultAllowedEnvironments(),
		CrossAccountRoleARNs:  map[string]string{},
		CrossAccountAllowlist: map[string]struct{}{},
		DryRun:                true,
		MaxConcurrency:        5,
	}
	if v := os.Getenv("TAG_ENVIRONMENT_MAP"); v != "" {
		for _, pair := range strings.Split(v, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			acct, env, ok := strings.Cut(pair, "=")
			if !ok {
				return nil, "", false, 0, fmt.Errorf("TAG_ENVIRONMENT_MAP entry %q missing '='", pair)
			}
			cfg.EnvironmentByAccount[strings.TrimSpace(acct)] = strings.TrimSpace(env)
		}
	}
	cfg.ManagedByValue = os.Getenv("TAG_MANAGEDBY_VALUE")
	if v := os.Getenv("TAG_CROSS_ACCOUNT_ROLE"); v != "" {
		cfg.CrossAccountRoleTemplate = v
	}
	if v := os.Getenv("TAG_CROSS_ACCOUNT_ROLES"); v != "" {
		for _, pair := range strings.Split(v, ",") {
			acct, arn, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if ok && acct != "" && arn != "" {
				cfg.CrossAccountRoleARNs[acct] = arn
			}
		}
	}
	if v := os.Getenv("TAG_ALLOWED_ACCOUNTS"); v != "" {
		for _, a := range strings.Split(v, ",") {
			if a = strings.TrimSpace(a); a != "" {
				cfg.CrossAccountAllowlist[a] = struct{}{}
			}
		}
	}
	cfg.ExternalID = os.Getenv("TAG_EXTERNAL_ID")
	if v := os.Getenv("TAG_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, "", false, 0, fmt.Errorf("TAG_DRY_RUN must be a boolean: %w", err)
		}
		cfg.DryRun = !b
	}
	if v := os.Getenv("TAG_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, "", false, 0, fmt.Errorf("TAG_MAX_CONCURRENCY must be a positive integer: %w", err)
		}
		cfg.MaxConcurrency = n
	}
	home := os.Getenv("TAG_HOME_ACCOUNT")
	if err := cfg.Validate(); err != nil {
		return nil, "", false, 0, err
	}
	return cfg, home, cfg.DryRun, cfg.MaxConcurrency, nil
}

func newLogger() *slog.Logger {
	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

func main() {
	logger := newLogger()
	cfg, home, dryRun, maxConc, err := configFromEnv()
	if err != nil {
		logger.Error("configuration error", "error", err.Error())
		os.Exit(1)
	}
	logger.Info("tag compliance lambda starting",
		"dry_run", dryRun, "max_concurrency", maxConc,
		"home_account", home, "managedby", cfg.ManagedByValue)

	factory, err := tagger.NewSDKFactory(context.Background(), cfg, home)
	if err != nil {
		logger.Error("aws factory init failed", "error", err.Error())
		os.Exit(1)
	}
	proc := pipeline.NewProcessor(cfg, factory, logger, dryRun, maxConc)

	awslambda.Start(func(ctx context.Context, batch sqsevents.SQSEvent) (sqsevents.SQSEventResponse, error) {
		return handleBatch(ctx, proc, logger, batch)
	})
}

// handleBatch processes an SQS batch with partial-failure reporting: only
// messages whose processing failed with a retryable error are returned for
// redelivery. Permanent failures and skips are dropped (acked).
func handleBatch(ctx context.Context, proc *pipeline.Processor, logger *slog.Logger, batch sqsevents.SQSEvent) (sqsevents.SQSEventResponse, error) {
	var response sqsevents.SQSEventResponse
	proc.PruneDedupe()

	for _, rec := range batch.Records {
		if err := ctx.Err(); err != nil {
			// Invocation canceled (shutdown / timeout): fail the remaining
			// records so the whole batch is redelivered later. Messages
			// already processed are idempotent, so reprocessing is safe.
			logger.Warn("invocation canceled, failing remaining records", "remaining_after", rec.MessageId)
			for _, remaining := range batch.Records {
				response.BatchItemFailures = append(response.BatchItemFailures,
					sqsevents.SQSBatchItemFailure{ItemIdentifier: remaining.MessageId})
			}
			return response, nil
		}

		result, err := proc.Process(ctx, []byte(rec.Body))
		if err == nil {
			continue // success, skip, or permanent failure: ack
		}
		if errs.Classify(err) == errs.Retryable {
			logger.Warn("batch item failure (retryable)",
				"message_id", rec.MessageId, "event_id", result.EventID, "error", err.Error())
			response.BatchItemFailures = append(response.BatchItemFailures,
				sqsevents.SQSBatchItemFailure{ItemIdentifier: rec.MessageId})
		} else {
			// Permanent: log loudly for the DLQ-avoidance runbook, but ack so
			// the queue does not churn. (Malformed/policy/not-found land here.)
			logger.Error("batch item failure (permanent, acked)",
				"message_id", rec.MessageId, "event_id", result.EventID, "error", err.Error())
		}
	}
	// Let any in-flight goroutines finish before the runtime freezes us.
	proc.Wait()
	return response, nil
}

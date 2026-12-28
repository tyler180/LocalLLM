// Command tag-compliance-lambda is the AWS Lambda entrypoint. It consumes
// SQS messages delivered by an EventBridge rule from a CloudTrail org trail,
// enforces the tag policy, and reports partial batch failures so successful
// messages are deleted while failed ones are redelivered (and eventually
// dead-lettered).
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/logx"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		// Misconfiguration is permanent: fail fast at init so the function
		// never goes live with a broken policy.
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	log := logx.New(cfg.LogLevel)
	log.Info("starting tag compliance lambda",
		"dry_run", cfg.DryRun,
		"conflict_policy", string(cfg.ConflictPolicy),
		"max_concurrency", cfg.MaxConcurrency,
		"accounts", len(cfg.AccountEnvironments))

	proc := pipeline.New(cfg, log, tagger.NewAWSFactory(cfg))

	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		msgs := make([]pipeline.Message, 0, len(sqsEvent.Records))
		for _, rec := range sqsEvent.Records {
			msgs = append(msgs, pipeline.Message{ID: rec.MessageId, Body: rec.Body})
		}

		results := proc.ProcessBatch(ctx, msgs)

		var failures []events.SQSBatchItemFailure
		for _, res := range results {
			if res.Retryable {
				failures = append(failures, events.SQSBatchItemFailure{
					ItemIdentifier: res.MessageID,
				})
			}
		}
		return events.SQSEventResponse{BatchItemFailures: failures}, nil
	})
}

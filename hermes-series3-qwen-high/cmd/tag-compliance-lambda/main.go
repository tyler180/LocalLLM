// Command tag-compliance-lambda is the AWS Lambda entrypoint. It receives
// batches of SQS messages (EventBridge-wrapped CloudTrail events), runs the
// tag compliance pipeline and reports partial batch failures via
// SQS ReportBatchItemFailures so only failed messages are redelivered.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	lambed "github.com/aws/aws-lambda-go/lambdacontext"

	"tagcompliance/internal/awsclient"
	"tagcompliance/internal/config"
	"tagcompliance/internal/logx"
	"tagcompliance/internal/pipeline"
)

func main() {
	cfg, err := config.LoadFromEnv(os.Getenv)
	if err != nil {
		// Configuration errors are deployment errors: fail fast at init so
		// the function never goes live with a broken policy.
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}

	logger := logx.New(os.Stdout, cfg.LogLevel)
	logger.Info("tag compliance lambda starting",
		"dry_run", cfg.DryRun,
		"max_concurrency", cfg.MaxConcurrency,
		"managed_by", cfg.ManagedBy,
		"mapped_accounts", len(cfg.AccountEnvironments),
		"cross_account_roles", len(cfg.CrossAccountRoles))

	factory, err := awsclient.NewAccountClientFactory(context.Background(), cfg, logger)
	if err != nil {
		logger.Error("failed to build AWS client factory", "error", err)
		os.Exit(1)
	}

	p := pipeline.New(cfg, logger, factory)

	lambda.Start(func(ctx context.Context, event events.SQSEvent) (events.SQSEventResponse, error) {
		// Attach Lambda request ID for traceable structured logs.
		if lc, ok := lambed.FromContext(ctx); ok {
			ctx = logx.IntoCtx(ctx, logger.With("request_id", lc.AwsRequestID))
			logger = logger.With("request_id", lc.AwsRequestID)
		}

		msgs := make([]pipeline.SQSMessage, 0, len(event.Records))
		for _, rec := range event.Records {
			msgs = append(msgs, pipeline.SQSMessage{
				MessageID: rec.MessageId,
				Body:      rec.Body,
			})
		}

		result := p.ProcessBatch(ctx, msgs)

		failed := result.FailedIDs()
		resp := events.SQSEventResponse{}
		for _, id := range failed {
			resp.BatchItemFailures = append(resp.BatchItemFailures,
				events.SQSBatchItemFailure{ItemIdentifier: id})
		}

		logger.Info("batch processed",
			"total", len(msgs),
			"succeeded", len(msgs)-len(failed),
			"failed", len(failed))
		return resp, nil
	})
}

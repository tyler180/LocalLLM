// Command lambda is the AWS Lambda entrypoint. It is a thin adapter: SQS
// events in, partial batch failures out, all policy work delegated to the
// pipeline package. AWS clients are constructed once per container and reused
// across invocations.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance-pipeline/internal/awsclient"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/logging"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
)

var log *slog.Logger

func main() {
	log = logging.New(os.Getenv("TAGPIPE_LOG_LEVEL"))

	cfg, err := config.Load()
	if err != nil {
		log.Error("configuration error", "error", err.Error())
		os.Exit(1)
	}
	log.Info("tag compliance lambda starting",
		"dry_run", cfg.DryRun,
		"max_concurrency", cfg.MaxConcurrency,
		"required_tags", fmt.Sprint(cfg.RequiredTags),
		"mapped_accounts", len(cfg.AccountEnv),
		"allowlisted_roles", len(cfg.Roles),
	)

	opts := pipeline.Options{Logger: log}
	if !cfg.DryRun {
		awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
		if err != nil {
			log.Error("aws config error", "error", err.Error())
			os.Exit(1)
		}
		opts.Writer = awsclient.SDKTagWriter{
			EC2: ec2.NewFromConfig(awsCfg),
			RDS: rds.NewFromConfig(awsCfg),
		}
		opts.Assumer = awsclient.STSAssumer{Client: sts.NewFromConfig(awsCfg)}
	}

	proc, err := pipeline.New(cfg, opts)
	if err != nil {
		log.Error("pipeline init error", "error", err.Error())
		os.Exit(1)
	}

	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		return handleBatch(ctx, proc, sqsEvent)
	})
}

func handleBatch(ctx context.Context, proc *pipeline.Processor, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	bodies := make([][]byte, 0, len(sqsEvent.Records))
	ids := make([]string, 0, len(sqsEvent.Records))
	for _, rec := range sqsEvent.Records {
		bodies = append(bodies, []byte(rec.Body))
		ids = append(ids, rec.MessageId)
	}

	results := proc.ProcessBatch(ctx, bodies, ids)

	var resp events.SQSEventResponse
	okCount, failedCount := 0, 0
	for _, r := range results {
		switch r.Outcome {
		case pipeline.OutcomeOK, pipeline.OutcomeSkip:
			okCount++
			log.Info("message processed",
				"message_id", r.MessageID,
				"event_id", r.EventID,
				"outcome", r.Outcome.String(),
				"reason", r.Reason)
		case pipeline.OutcomeRetry, pipeline.OutcomeFail:
			failedCount++
			// Report as a batch item failure: SQS returns the message to the
			// queue (visibility timeout expires) and the redrive policy moves
			// it to the DLQ after maxReceiveCount.
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{
				ItemIdentifier: r.MessageID,
			})
			log.Error("message failed",
				"message_id", r.MessageID,
				"event_id", r.EventID,
				"outcome", r.Outcome.String(),
				"reason", r.Reason,
				"detail", fmt.Sprint(r.Detail))
		}
	}
	log.Info("batch complete",
		"total", len(results), "ok", okCount, "failed", failedCount,
		"batch_item_failures", len(resp.BatchItemFailures))
	return resp, nil
}

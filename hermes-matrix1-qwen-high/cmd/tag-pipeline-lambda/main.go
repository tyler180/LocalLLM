// Command tag-pipeline-lambda is the AWS Lambda entrypoint: an SQS event
// source mapping handler that evaluates CloudTrail tag compliance and applies
// missing tags via partial batch failure reporting.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	sqsevents "github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/orchestrator"
	"github.com/example/tag-compliance-pipeline/internal/remediate"
)

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		// Fail fast at init: misconfiguration should surface immediately.
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(1)
	}
	log := newLogger(cfg.LogLevel)
	slog.SetDefault(log)

	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Error("loading AWS config", "err", err)
		os.Exit(1)
	}

	remediator := &remediate.Remediator{
		EC2:    ec2.NewFromConfig(awsCfg),
		RDS:    rds.NewFromConfig(awsCfg),
		DryRun: cfg.DryRun,
	}

	orch := orchestrator.New(orchestrator.Config{
		Policy:     cfg.Policy,
		Remediator: remediator,
		Logger:     log,
	})

	log.Info("tag compliance pipeline starting",
		"dryRun", cfg.DryRun,
		"skipASGManaged", cfg.Policy.SkipASGManaged,
		"managedByDefault", cfg.Policy.ManagedByValue != "",
		"environmentsMapped", len(cfg.Policy.Environments),
		"allowedRoles", len(cfg.Policy.AllowedRoleARNs))

	lambda.Start(func(ctx context.Context, event sqsevents.SQSEvent) (sqsevents.SQSEventResponse, error) {
		msgs := orchestrator.FromSQSEvent(event)
		report := orch.ProcessBatch(ctx, msgs)
		log.Info("batch complete", "summary", report.Summary())
		return sqsevents.SQSEventResponse{
			BatchItemFailures: report.ToBatchItemFailures(),
		}, nil
	})
}

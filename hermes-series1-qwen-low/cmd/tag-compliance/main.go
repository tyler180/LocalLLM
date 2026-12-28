// Command tag-compliance is the AWS Lambda entrypoint. It consumes SQS
// batches of EventBridge-wrapped CloudTrail events and enforces the tagging
// policy. Dry-run is enabled unless DRY_RUN=false.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/example/tag-compliance/internal/clients"
	"github.com/example/tag-compliance/internal/pipeline"
	"github.com/example/tag-compliance/internal/policy"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := policy.LoadFromEnv()
	if cfg != nil {
		cfg.HomeAccount = os.Getenv("HOME_ACCOUNT")
	}
	if err != nil {
		// A bad configuration must not start silently in dry-run; fail fast
		// so CloudWatch alarms fire and the operator fixes the env.
		logger.Error("fatal configuration error", "err", err)
		os.Exit(1)
	}

	factory, err := clients.NewAWSFactory(context.Background(), cfg)
	if err != nil {
		logger.Error("fatal client factory error", "err", err)
		os.Exit(1)
	}

	proc := pipeline.New(pipeline.Deps{Cfg: cfg, Factory: factory, Log: logger})
	logger.Info("tag-compliance lambda ready",
		"dry_run", cfg.DryRun,
		"max_concurrency", cfg.MaxConcurrency,
		"home_account", cfg.HomeAccount)

	lambda.Start(proc.HandleLambda)
}

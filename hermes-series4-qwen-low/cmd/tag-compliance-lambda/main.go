// Command tag-compliance-lambda is the AWS Lambda entrypoint for the tag
// compliance pipeline. It consumes SQS batches containing EventBridge
// envelopes that wrap CloudTrail API-call events and enforces tagging policy
// on the resources created by those calls.
package main

import (
	"context"
	"log/slog"
	"os"
	"strings"

	awslambda "github.com/aws/aws-lambda-go/lambda"
	sdkconfig "github.com/aws/aws-sdk-go-v2/config"

	"tagcompliance/internal/awsapi"
	"tagcompliance/internal/config"
	"tagcompliance/internal/pipeline"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	level := new(slog.LevelVar)
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level.Set(slog.LevelDebug)
	case "warn", "warning":
		level.Set(slog.LevelWarn)
	case "error":
		level.Set(slog.LevelError)
	default:
		level.Set(slog.LevelInfo)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	awsCfg, err := sdkconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		logger.Error("unable to load AWS configuration", "error", err)
		os.Exit(1)
	}

	factory := awsapi.NewSDKFactory(awsCfg, os.Getenv("AWS_ACCOUNT_ID"), cfg.AllowedRoleArns)
	processor := pipeline.NewProcessor(cfg, factory, logger)

	logger.Info("tag compliance lambda starting",
		"dry_run", cfg.DryRun,
		"required_tags", cfg.RequiredTags,
		"max_concurrency", cfg.MaxConcurrency,
	)

	awslambda.Start(processor.HandleBatch)
}

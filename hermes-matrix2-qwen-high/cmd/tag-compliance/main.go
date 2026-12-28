// Command tag-compliance is the Lambda entrypoint for the multi-account tag
// compliance pipeline. It consumes SQS batches containing CloudTrail management
// events (delivered via EventBridge) and enforces the required tagging policy
// on newly created EC2, EBS and RDS resources.
package main

import (
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"

	"tag-compliance/internal/awsclients"
	"tag-compliance/internal/pipeline"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := pipeline.ConfigFromEnv(os.Getenv)
	if err != nil {
		// Misconfiguration is fatal at cold start; surfacing it loudly beats
		// silently running with a weaker policy.
		logger.Error("config_error", "error", err)
		os.Exit(1)
	}

	factory := awsclients.New(cfg, logger)
	handler := pipeline.NewHandler(cfg, factory, logger)

	lambda.Start(handler.HandleSQS)
}

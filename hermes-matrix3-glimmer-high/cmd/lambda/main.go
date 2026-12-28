package main

import (
	"context"
	"log/slog"
	"os"

	lambdaevents "github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagcompliance/internal/awsclients"
	"tagcompliance/internal/config"
	"tagcompliance/internal/processor"
)

// handler is the Lambda entry point. It returns only retryable items as
// BatchItemFailures (functionResponseTypes: ReportBatchItemFailures in
// the event source mapping) so successful and permanently-failed
// messages are deleted from SQS while retryable ones are redelivered.
func handler(ctx context.Context, batch lambdaevents.SQSEvent) (lambdaevents.SQSEventResponse, error) {
	cfg, err := config.FromEnv()
	if err != nil {
		return lambdaevents.SQSEventResponse{}, err
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_DEFAULT_REGION")
	}
	base, err := awsclients.LoadBaseConfig(ctx, region)
	if err != nil {
		return lambdaevents.SQSEventResponse{}, err
	}
	tagger := awsclients.NewAWSTagger(cfg, base, awsclients.AssumeRoleWith(base))
	p := processor.New(cfg, tagger, slog.Default())
	return p.Process(ctx, batch), nil
}

func main() {
	// Structured JSON logs on stdout: Lambda captures them to CloudWatch.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	lambda.Start(handler)
}

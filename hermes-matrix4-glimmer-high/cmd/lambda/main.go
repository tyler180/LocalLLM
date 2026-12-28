package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"example.com/tag-compliance/internal/awsclients"
	"example.com/tag-compliance/internal/config"
	"example.com/tag-compliance/internal/handler"
	"example.com/tag-compliance/internal/retry"
)

// Lambda entrypoint. Configuration errors are fatal at cold start:
// refusing to run is safer than silently tagging with no environment
// mapping or no managedby value.
func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	cfg, err := config.FromEnv(nil)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	client, err := awsclients.New(context.Background(), cfg)
	if err != nil {
		log.Error("failed to build AWS clients", "error", err)
		os.Exit(1)
	}
	h := handler.New(cfg, client, log, retry.DefaultOptions())
	lambda.Start(func(ctx context.Context, ev events.SQSEvent) (events.SQSEventResponse, error) {
		return h.Process(ctx, ev)
	})
}

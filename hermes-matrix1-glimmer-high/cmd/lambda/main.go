// Command lambda is the SQS -> tag-compliance Lambda entrypoint. It wires
// configuration, a real AWS SDK v2 provider, the processor and the
// partial-failure handler, and starts the Lambda runtime.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"example.com/tagcompliance/internal/clients"
	"example.com/tagcompliance/internal/config"
	"example.com/tagcompliance/internal/handler"
	"example.com/tagcompliance/internal/processor"
)

func main() {
	// Structured JSON logs to stdout (CloudWatch Logs).
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		logger.Error("invalid configuration", "error", err.Error())
		os.Exit(1)
	}
	logger.Info("starting tag-compliance lambda",
		"dry_run", cfg.DryRun, "managedby", cfg.ManagedBy,
		"accounts", len(cfg.AccountEnvironments), "trusted_roles", len(cfg.TrustedRoles),
		"max_concurrency", cfg.MaxConcurrency)

	provider, err := clients.NewSDKProvider(context.Background(), cfg)
	if err != nil {
		logger.Error("failed to load AWS config", "error", err.Error())
		os.Exit(1)
	}
	proc, err := processor.New(cfg, provider, logger)
	if err != nil {
		logger.Error("failed to build processor", "error", err.Error())
		os.Exit(1)
	}
	h := handler.New(proc, logger)

	lambda.Start(func(ctx context.Context, ev events.SQSEvent) (handler.Response, error) {
		in := handler.SQSEvent{Records: make([]handler.SQSRecord, 0, len(ev.Records))}
		for _, r := range ev.Records {
			in.Records = append(in.Records, handler.SQSRecord{MessageID: r.MessageId, Body: r.Body})
		}
		resp, err := h.Handle(ctx, in)
		if err != nil {
			logger.Error("handler error", "error", err.Error())
			return handler.Response{BatchItemFailures: []handler.BatchItemFailure{}}, err
		}
		if len(resp.BatchItemFailures) > 0 {
			// Log only IDs; never log message bodies (they contain caller
			// account details). The failures are returned to SQS, not logged
			// as batch-level errors, because other records succeeded.
			logger.Warn("partial batch failure", "failed_message_ids", batchIDs(resp))
		}
		return resp, nil
	})
}

func batchIDs(resp handler.Response) []string {
	ids := make([]string, 0, len(resp.BatchItemFailures))
	for _, f := range resp.BatchItemFailures {
		ids = append(ids, f.ItemIdentifier)
	}
	return ids
}

// keep the json import used if handler.Response is marshalled by the
// runtime via reflection; the runtime handles it, but a reference avoids
// accidental removal during refactors.
var _ = json.Marshal

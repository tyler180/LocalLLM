package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strconv"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"

	"tagcompliance/internal/client"
	"tagcompliance/internal/tagging"
)

var processor *tagging.Processor

func main() {
	lambda.Start(handleSQSEvent)
}

func initProcessor() error {
	if processor != nil {
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	base, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return err
	}
	factory, err := client.NewFactory(base, cfg.RoleARNs)
	if err != nil {
		return err
	}
	processor = tagging.NewProcessor(cfg, factory.Make, slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	return nil
}

func loadConfig() (tagging.Config, error) {
	var cfg tagging.Config
	if raw := os.Getenv("TAG_CONFIG_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return cfg, err
		}
	}
	if cfg.AccountEnvironments == nil {
		cfg.AccountEnvironments = map[string]string{}
	}
	if cfg.RoleARNs == nil {
		cfg.RoleARNs = map[string]string{}
	}
	if cfg.ManagedBy == "" {
		cfg.ManagedBy = "tag-compliance"
	}
	if v := os.Getenv("DRY_RUN"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.DryRun = b
		}
	} else if !cfg.DryRun {
		// Dry-run is the default unless explicitly configured off.
		cfg.DryRun = true
	}
	return cfg, nil
}

func handleSQSEvent(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	if err := initProcessor(); err != nil {
		return events.SQSEventResponse{}, err
	}
	msgs := make([]tagging.Message, 0, len(sqsEvent.Records))
	for _, r := range sqsEvent.Records {
		msgs = append(msgs, tagging.Message{MessageID: r.MessageId, Body: r.Body})
	}
	results := processor.ProcessBatch(ctx, msgs)
	resp := events.SQSEventResponse{}
	for _, res := range results {
		if res.Err != nil {
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: res.MessageID})
		}
	}
	return resp, nil
}

// compile-time guard: handler must keep the SDK event types.
var _ aws.Config

// Command lambda is the AWS Lambda entrypoint. It adapts an SQS batch
// (aws-lambda-go events) to the internal handler and returns partial
// batch failures so only failed records are retried by SQS.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tag-compliance/internal/compliance"
	"tag-compliance/internal/handler"
	"tag-compliance/internal/tagging"
)

func envJSONMap(name string) (map[string]string, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return map[string]string{}, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func loadConfig() (compliance.Config, error) {
	dryRun := true
	if v := os.Getenv("TAG_COMPLIANCE_DRY_RUN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return compliance.Config{}, fmt.Errorf("TAG_COMPLIANCE_DRY_RUN: %w", err)
		}
		dryRun = b
	}
	envs, err := envJSONMap("TAG_COMPLIANCE_ACCOUNT_ENVIRONMENTS")
	if err != nil {
		return compliance.Config{}, err
	}
	roles, err := envJSONMap("TAG_COMPLIANCE_ALLOWED_ROLES")
	if err != nil {
		return compliance.Config{}, err
	}
	cfg := compliance.Config{
		DryRun:              dryRun,
		ManagedBy:           os.Getenv("TAG_COMPLIANCE_MANAGED_BY"),
		AccountEnvironments: envs,
		AllowedRoles:        roles,
		CentralAccountID:    os.Getenv("TAG_COMPLIANCE_CENTRAL_ACCOUNT_ID"),
	}
	return cfg.WithDefaults(), nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	tagger, err := tagging.NewRealTagger(context.Background())
	if err != nil {
		logger.Error("create tagger", "error", err)
		os.Exit(1)
	}
	h, err := handler.NewHandler(cfg, tagger, logger, nil)
	if err != nil {
		logger.Error("create handler", "error", err)
		os.Exit(1)
	}
	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		msgs := make([]handler.Message, 0, len(sqsEvent.Records))
		for _, r := range sqsEvent.Records {
			msgs = append(msgs, handler.Message{MessageID: r.MessageId, Body: r.Body})
		}
		failures := h.ProcessBatch(ctx, msgs)
		resp := events.SQSEventResponse{}
		for _, f := range failures {
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: f.ItemIdentifier})
		}
		logger.Info("batch processed", "received", len(msgs), "failures", len(resp.BatchItemFailures), "dry_run", cfg.DryRun)
		return resp, nil
	})
}

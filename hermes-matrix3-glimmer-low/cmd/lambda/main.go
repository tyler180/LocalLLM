package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strconv"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"github.com/example/tagcompliance/internal/awsapi"
	"github.com/example/tagcompliance/internal/handler"
)

func main() {
	cfg := handler.Config{
		DryRun:         dryRunEnv(),
		ManagedBy:      os.Getenv("MANAGED_BY"),
		MaxConcurrency: 5,
	}
	if raw := os.Getenv("ACCOUNT_ENV_MAPPING"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &cfg.AccountEnv)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	client, err := awsapi.LoadBase(context.Background())
	if err != nil {
		panic(err)
	}
	ac := awsapi.Client{Base: client, RoleARNTemplate: os.Getenv("ROLE_ARN_TEMPLATE")}
	lambda.Start(func(ctx context.Context, e events.SQSEvent) (events.SQSEventResponse, error) {
		return handler.ProcessBatch(ctx, e, cfg, ac, log)
	})
}

func dryRunEnv() bool {
	v := os.Getenv("DRY_RUN")
	if v == "" {
		return true // dry-run by default
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

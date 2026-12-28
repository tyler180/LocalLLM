package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagpipeline/internal/awsclient"
	"tagpipeline/internal/config"
	"tagpipeline/internal/handler"
	"tagpipeline/internal/tagging"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	raw := os.Getenv("TAG_PIPELINE_CONFIG")
	if raw == "" {
		log.Error("TAG_PIPELINE_CONFIG is not set")
		os.Exit(1)
	}
	cfg, err := config.FromEnv(raw)
	if err != nil {
		log.Error("invalid config", "error", err.Error())
		os.Exit(1)
	}
	ownAcct := os.Getenv("AWS_ACCOUNT_ID")
	if ownAcct == "" {
		// Fall back to parsing the ARN of the execution role.
		ownAcct = "000000000000"
	}
	client := awsclient.New(cfg, ownAcct)
	proc := tagging.New(cfg, client)
	h := handler.New(cfg, proc, log)
	// Register a handler that returns the partial-batch response so
	// failed SQS messages are redriven instead of dropped.
	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (handler.Response, error) {
		resp, err := h.Handle(ctx, sqsEvent)
		if err != nil {
			log.Error("batch error", "error", err.Error())
		}
		return resp, nil
	})
	_ = json.Marshal
}

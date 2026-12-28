package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awsclient "tagpipeline/internal/aws"
	"tagpipeline/internal/config"
	"tagpipeline/internal/processor"
)

func handler(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	cfg, err := config.Parse(os.Getenv("TAG_PIPELINE_CONFIG"))
	if err != nil {
		return events.SQSEventResponse{}, err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// In production, load default AWS config (execution role) and assume per-account roles.
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return events.SQSEventResponse{}, err
	}
	_ = awsCfg
	// NOTE: tests never invoke this handler; it is exercised only by deployed Lambda.
	// Client construction is deferred to first use via processor to keep handler testable offline.
	client := awsclient.New(awsCfg.Credentials, cfg)
	proc := processor.New(cfg, client, log)
	records := make([]processor.Record, 0, len(sqsEvent.Records))
	for _, r := range sqsEvent.Records {
		// EventBridge -> SQS: body is the EventBridge envelope; unwrap detail if present.
		body := unwrapEnvelope(r.Body)
		records = append(records, processor.Record{MessageID: r.MessageId, Body: body})
	}
	results := proc.ProcessBatch(ctx, records)
	resp := events.SQSEventResponse{}
	for _, res := range results {
		if !res.Success {
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: res.MessageID})
		}
	}
	return resp, nil
}

func unwrapEnvelope(body string) string {
	var env struct {
		Detail json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &env); err == nil && len(env.Detail) > 0 {
		return string(env.Detail)
	}
	return body
}

func main() {
	lambda.Start(handler)
}

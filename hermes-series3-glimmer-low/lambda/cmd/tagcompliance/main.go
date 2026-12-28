package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/clients"
	"tagcompliance/internal/config"
	"tagcompliance/internal/handler"
)

func main() {
	// Handler is built lazily on first invocation so local unit tests
	// never need AWS credentials.
	lambda.Start(func(ctx context.Context, ev events.SQSEvent) (handler.BatchResponse, error) {
		cfg, err := config.LoadFromEnv()
		if err != nil {
			return handler.BatchResponse{BatchItemFailures: []handler.BatchItemFailure{}}, err
		}
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return handler.BatchResponse{}, err
		}
		_ = aws.Config{}
		factory := clients.NewFactory(awsCfg, sts.NewFromConfig(awsCfg), cfg.CrossAccountRole, os.Getenv("CROSS_ACCOUNT_EXTERNAL_ID"))
		h := &handler.Handler{
			Cfg: cfg,
			Factory: func(ctx context.Context, accountID, region string) (handler.ResourceClient, error) {
				return factory.Get(ctx, accountID, region)
			},
			Logger:      slog.New(slog.NewJSONHandler(os.Stdout, nil)),
			MaxAttempts: cfg.MaxAttempts,
		}
		// Convert aws-lambda-go SQSEvent to internal type.
		recs := make([]handler.SQSRecord, len(ev.Records))
		for i, r := range ev.Records {
			recs[i] = handler.SQSRecord{MessageID: r.MessageId, ReceiptHandle: r.ReceiptHandle, Body: r.Body}
		}
		resp, err := h.Handle(ctx, handler.SQSEvent{Records: recs})
		if err != nil {
			return resp, err
		}
		// Lambda Go runtime serializes the returned struct as the
		// partial-failure response (batchItemFailures).
		_, _ = json.Marshal(resp)
		return resp, nil
	})
}

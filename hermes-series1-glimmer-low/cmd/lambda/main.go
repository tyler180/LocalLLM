package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagcompliance/internal/clients"
	"tagcompliance/internal/config"
	"tagcompliance/internal/handler"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.Load()
	if err != nil {
		log.Error("config load failed", "error", err)
		os.Exit(1)
	}
	proc := handler.NewProcessor(cfg, clients.Factory(cfg), log)
	lambda.Start(func(ctx context.Context, ev events.SQSEvent) (handler.PartialResponse, error) {
		converted := handler.SQSEvent{Records: make([]handler.SQSRecord, 0, len(ev.Records))}
		for _, r := range ev.Records {
			converted.Records = append(converted.Records, handler.SQSRecord{
				MessageID: r.MessageId, ReceiptHandle: r.ReceiptHandle, Body: r.Body,
			})
		}
		resp := proc.Process(ctx, converted)
		if len(resp.BatchItemFailures) > 0 {
			log.Warn("partial batch failures", "failures", resp.BatchItemFailures)
		}
		_ = json.Marshal
		return resp, nil
	})
}

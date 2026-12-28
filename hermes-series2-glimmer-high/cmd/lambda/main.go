// Command lambda is the SQS-triggered tag-compliance function. It
// parses CloudTrail events delivered via EventBridge, enforces the
// required tags, and reports per-item failures for partial batch
// response (ReportBatchItemFailures).
//
// Configuration comes from environment variables (see internal/config):
// DRY_RUN (default true), TAG_ENVIRONMENT_BY_ACCOUNT, TAG_ROLE_BY_ACCOUNT,
// TAG_MANAGED_BY, TAG_OWN_ACCOUNT_ID, TAG_MAX_RETRIES,
// TAG_MAX_CONCURRENCY.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagcompliance/internal/config"
	"tagcompliance/internal/handler"
	"tagcompliance/internal/tagging"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.LoadFromEnv(os.Getenv)
	if err != nil {
		log.Error("invalid configuration", "error", err.Error())
		os.Exit(1)
	}
	// The real tagger is built lazily on first use by the Lambda runtime
	// environment; building it here only loads the default config chain
	// and makes no AWS calls. If it fails, log and exit rather than
	// serving a half-configured function.
	tagger, err := tagging.NewRealTagger(context.Background(), cfg)
	if err != nil {
		log.Error("failed to build tagger", "error", err.Error())
		os.Exit(1)
	}
	processor := handler.NewProcessor(cfg, tagger, log)

	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		msgs := make([]handler.Message, 0, len(sqsEvent.Records))
		for _, rec := range sqsEvent.Records {
			msgs = append(msgs, handler.Message{MessageID: rec.MessageId, Body: rec.Body})
		}
		failures, err := processor.Process(ctx, msgs)
		resp := events.SQSEventResponse{}
		for _, f := range failures {
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.SQSBatchItemFailure{
				ItemIdentifier: f.ItemIdentifier,
			})
		}
		if err != nil {
			log.Warn("batch finished with context error; reporting item failures",
				"failures", len(resp.BatchItemFailures), "error", err.Error())
			// Return the partial response, not a whole-invocation error:
			// items that succeeded were already handled, and the failed
			// items will be redriven by SQS.
			return resp, nil
		}
		return resp, nil
	})
}

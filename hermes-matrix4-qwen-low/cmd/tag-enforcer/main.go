// Command tag-enforcer is the Lambda entrypoint. It consumes EventBridge
// CloudTrail notifications delivered to SQS and enforces tag compliance on
// newly created EC2 instances, EBS volumes and RDS instances.
//
// With ReportBatchItemFailures enabled on the event source mapping, the
// handler returns BatchItemFailures so only failed messages are retried and
// eventually redriven to the DLQ.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"tagcompliance/internal/awsapi"
	"tagcompliance/internal/config"
	"tagcompliance/internal/handler"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load()
	if err != nil {
		log.Error("config error", "error", err)
		os.Exit(1)
	}

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_DEFAULT_REGION")
	}
	if region == "" {
		region = "us-east-1"
	}

	// In dry-run mode the pipeline only evaluates and logs; building the
	// real tagger is skipped so the function works even where tagging
	// permissions are not (yet) granted. Client construction itself never
	// contacts AWS; API calls happen per event.
	var tagger awsapi.Tagger = nopTagger{}
	if !cfg.DryRun {
		t, err := awsapi.NewAWSTagger(context.Background(), region, cfg.AssumeRoleName, "tag-enforcer")
		if err != nil {
			log.Error("tagger init failed", "error", err)
			os.Exit(1)
		}
		tagger = t
	}

	h := handler.New(cfg, tagger, log)

	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (handler.BatchResult, error) {
		return h.Handle(ctx, sqsEvent)
	})
}

// nopTagger is used in dry-run mode: nothing is ever written.
type nopTagger struct{}

func (nopTagger) CurrentTags(ctx context.Context, account, region, service, resourceID string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (nopTagger) AddTags(ctx context.Context, account, region, service, resourceID string, tags map[string]string) error {
	return nil
}

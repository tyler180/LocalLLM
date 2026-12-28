// Command tag-compliance is the AWS Lambda entrypoint. It consumes an SQS
// batch of EventBridge-wrapped CloudTrail events, runs the tag compliance
// pipeline, and reports partial batch failures so only failed messages are
// redelivered.
//
// Environment:
//
//	TAG_ACCOUNT_ENV, TAG_ALLOWED_ROLES, TAG_REQUIRED_TAGS, TAG_DRY_RUN,
//	TAG_MAX_CONCURRENCY, TAG_DLQ_NAME, TAG_ROLE_NAME, TAG_LOG_LEVEL, ...
//	(see internal/config for the full list and defaults)
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/example/tag-compliance-pipeline/internal/applier"
	"github.com/example/tag-compliance-pipeline/internal/config"
	lambdasqs "github.com/example/tag-compliance-pipeline/internal/lambdasqs"
	"github.com/example/tag-compliance-pipeline/internal/logging"
	"github.com/example/tag-compliance-pipeline/internal/models"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
)

// BatchItemFailure is the SQS partial-batch-failure response element. The
// Lambda runtime serializes the handler's returned slice; ItemIdentifier
// must be the message ID of each record that should be retried.
type BatchItemFailure = lambdasqs.BatchItemFailure

// Handler is the Lambda handler. Exported for tests.
type Handler struct {
	cfg  config.Config
	pipe *pipeline.Pipeline
}

// SQSClient is the subset of the SQS API the DLQ mover uses.
type SQSClient interface {
	SendMessage(ctx context.Context, params *sqs.SendMessageInput, optFns ...func(*sqs.Options)) (*sqs.SendMessageOutput, error)
	DeleteMessage(ctx context.Context, params *sqs.DeleteMessageInput, optFns ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error)
}

// New builds a handler from ambient configuration and (unless dry-run)
// ambient AWS credentials. It returns an error if configuration is invalid.
func New(ctx context.Context) (*Handler, error) {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	log := logging.New(os.Stdout, cfg.LogLevel)
	ctx = logging.WithLogger(ctx, log)

	var tagger applier.Tagger
	if !cfg.DryRun {
		live, err := applier.NewAWSLive(ctx, cfg.RoleName, cfg.ExternalID)
		if err != nil {
			return nil, fmt.Errorf("aws tagger: %w", err)
		}
		tagger = live
	}

	var mover pipeline.DLQMover
	if cfg.DLQName != "" {
		base, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("load aws config: %w", err)
		}
		client := sqs.NewFromConfig(base)
		out, err := client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{
			QueueName: aws.String(cfg.DLQName),
		})
		if err != nil {
			return nil, fmt.Errorf("resolve dlq url: %w", err)
		}
		mover = &sqsMover{
			client:    client,
			dlqURL:    aws.ToString(out.QueueUrl),
			sourceURL: os.Getenv("TAG_SOURCE_QUEUE_URL"),
		}
	}

	pipe, err := pipeline.New(cfg, tagger, mover)
	if err != nil {
		return nil, err
	}
	return &Handler{cfg: cfg, pipe: pipe}, nil
}

// NewWithDeps builds a handler with injected dependencies (used by tests).
func NewWithDeps(cfg config.Config, tagger applier.Tagger, mover pipeline.DLQMover) *Handler {
	pipe, err := pipeline.New(cfg, tagger, mover)
	if err != nil {
		panic(err)
	}
	return &Handler{cfg: cfg, pipe: pipe}
}

// Handle processes one SQS batch and returns partial batch item failures.
func (h *Handler) Handle(ctx context.Context, event lambdasqs.SQSEvent) ([]BatchItemFailure, error) {
	log := logging.FromCtx(ctx)
	records := make([]models.SQSRecord, 0, len(event.Records))
	for _, r := range event.Records {
		records = append(records, models.SQSRecord{
			MessageID:     r.MessageID,
			ReceiptHandle: r.ReceiptHandle,
			Body:          r.Body,
			Attributes:    r.Attributes,
		})
	}

	results := h.pipe.ProcessBatch(ctx, records)

	failures := make([]BatchItemFailure, 0, len(results))
	for _, res := range results {
		switch res.Status {
		case pipeline.StatusApplied, pipeline.StatusDryRun,
			pipeline.StatusSkipped, pipeline.StatusDuplicate, pipeline.StatusConflict:
			// success paths: SQS deletes the message
		case pipeline.StatusError:
			if res.Retryable {
				failures = append(failures, BatchItemFailure{ItemIdentifier: res.MessageID})
			}
			// Non-retryable errors were dead-lettered by the mover (or will
			// be after MaxReceiveCount via the redrive policy); either way we
			// do not block the rest of the batch.
		}
		log.Info("batch_item_result",
			"messageId", res.MessageID, "status", res.Status,
			"reason", res.Reason, "retryable", res.Retryable)
	}
	if len(failures) > 0 {
		log.Warn("partial_batch_failure", "failed", len(failures), "total", len(event.Records))
	}
	return failures, nil
}

// sqsMover implements pipeline.DLQMover over the real SQS API.
type sqsMover struct {
	client    SQSClient
	dlqURL    string
	sourceURL string
}

func (m *sqsMover) MoveToDLQ(ctx context.Context, receiptHandle, body, reason string) error {
	if m.client == nil || m.dlqURL == "" {
		return errors.New("dlq not configured")
	}
	_, err := m.client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(m.dlqURL),
		MessageBody: aws.String(body),
		MessageAttributes: map[string]sqstypes.MessageAttributeValue{
			"DeadLetterReason": {
				DataType:    aws.String("String"),
				StringValue: aws.String(truncate(reason, 256)),
			},
		},
	})
	if err != nil {
		return fmt.Errorf("send to dlq: %w", err)
	}
	if m.sourceURL != "" {
		if _, err := m.client.DeleteMessage(ctx, &sqs.DeleteMessageInput{
			QueueUrl:      aws.String(m.sourceURL),
			ReceiptHandle: aws.String(receiptHandle),
		}); err != nil {
			return fmt.Errorf("delete source message: %w", err)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func main() {
	lambda.Start(func(ctx context.Context, event lambdasqs.SQSEvent) ([]BatchItemFailure, error) {
		h, err := New(ctx)
		if err != nil {
			return nil, err
		}
		return h.Handle(logging.WithLogger(ctx, logging.New(os.Stdout, h.cfg.LogLevel)), event)
	})
}

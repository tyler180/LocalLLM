// Command tag-compliance-lambda is the AWS Lambda entrypoint.
//
// It consumes SQS messages (EventBridge -> SQS target), parses
// EventBridge/CloudTrail events, evaluates the tag compliance policy and
// applies or plans tag writes via EC2/RDS APIs, reporting partial batch
// failures back to SQS so only failed messages are redelivered.
//
// Environment:
//
//	TAG_POLICY_JSON     inline tag policy document (see internal/policy)
//	TAG_DRY_RUN         "true"/"false"; overrides the policy dry_run flag
//	TAG_MAX_CONCURRENCY in-flight message cap (default 5)
//	LOG_LEVEL           debug|info|warn|error (default info)
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	awsevents "github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	lambdaaws "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
	"github.com/example/tag-compliance-pipeline/internal/policy"
)

func main() {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	pcfg, err := policy.ParseConfig([]byte(os.Getenv("TAG_POLICY_JSON")))
	if err != nil {
		logger.Error("invalid TAG_POLICY_JSON", "error", err)
		os.Exit(1)
	}
	if v := os.Getenv("TAG_DRY_RUN"); v == "true" {
		t := true
		pcfg.DryRun = &t
	} else if v == "false" {
		f := false
		pcfg.DryRun = &f
	}

	maxConcurrency := pipeline.DefaultMaxConcurrency
	if v := os.Getenv("TAG_MAX_CONCURRENCY"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			maxConcurrency = n
		}
	}

	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		logger.Error("load aws config", "error", err)
		os.Exit(1)
	}

	provider := NewSDKClientProvider(awsCfg, logger)
	evaluator := policy.NewEvaluator(pcfg)
	handler := pipeline.New(evaluator, provider, logger, pipeline.Options{
		MaxConcurrency: maxConcurrency,
	})

	logger.Info("tag compliance lambda ready",
		"dry_run", pcfg.IsDryRun(),
		"max_concurrency", maxConcurrency,
		"pipeline_account", pcfg.PipelineAccountID)

	lambda.Start(func(ctx context.Context, event awsevents.SQSEvent) (awsevents.SQSEventResponse, error) {
		return handleBatch(ctx, handler, logger, event)
	})
}

func handleBatch(ctx context.Context, handler *pipeline.Handler, logger *slog.Logger, event awsevents.SQSEvent) (awsevents.SQSEventResponse, error) {
	msgs := make([]pipeline.SQSMessage, 0, len(event.Records))
	for _, m := range event.Records {
		attrs := make(map[string]string, len(m.Attributes))
		for k, v := range m.Attributes {
			attrs[k] = v
		}
		msgs = append(msgs, pipeline.SQSMessage{
			MessageID:     m.MessageId,
			ReceiptHandle: m.ReceiptHandle,
			Body:          m.Body,
			Attributes:    attrs,
		})
	}

	results := handler.ProcessBatch(ctx, msgs)

	var failures []awsevents.SQSBatchItemFailure
	var succeeded, failed int
	for _, r := range results {
		if r.Success {
			succeeded++
			continue
		}
		failed++
		failures = append(failures, awsevents.SQSBatchItemFailure{ItemIdentifier: r.MessageID})
		args := []any{"message_id", r.MessageID, "retryable", r.Retryable}
		if r.Err != nil {
			args = append(args, "error", r.Err.Error())
		}
		logger.Error("batch item failed", args...)
	}
	logger.Info("batch processed", "total", len(msgs), "succeeded", succeeded, "failed", failed)

	return awsevents.SQSEventResponse{BatchItemFailures: failures}, nil
}

// ---------------------------------------------------------------------------
// SDK client provider with per-account assumed-role caching
// ---------------------------------------------------------------------------

type accountClients struct {
	ec2     *ec2.Client
	rds     *rds.Client
	expires time.Time
}

// SDKClientProvider implements pipeline.ClientProvider using AWS SDK v2.
// For member accounts it assumes the allowlisted cross-account role via
// STS and caches the assumed credentials until shortly before expiry,
// then rebuilds the service clients. The home account uses the Lambda
// execution role directly.
type SDKClientProvider struct {
	base    lambdaaws.Config
	log     *slog.Logger
	sts     *sts.Client
	mu      sync.Mutex
	clients map[string]accountClients
}

// NewSDKClientProvider builds the provider.
func NewSDKClientProvider(base lambdaaws.Config, log *slog.Logger) *SDKClientProvider {
	return &SDKClientProvider{
		base:    base,
		log:     log,
		sts:     sts.NewFromConfig(base),
		clients: map[string]accountClients{},
	}
}

// clientsFor returns cached or freshly built per-account clients.
// roleARN == "" means the pipeline's home account.
func (p *SDKClientProvider) clientsFor(ctx context.Context, accountID, roleARN string) (accountClients, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Reuse cached clients while credentials are fresh (refresh 5 minutes
	// before STS session expiry).
	if c, ok := p.clients[accountID]; ok && roleARN == "" == (c.ec2 != nil) && time.Now().Add(5*time.Minute).Before(c.expires) {
		return c, nil
	}

	cfg := p.base.Copy()
	if roleARN != "" {
		sessionName := "tag-compliance-" + accountID
		out, err := p.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         &roleARN,
			RoleSessionName: &sessionName,
		})
		if err != nil {
			return accountClients{}, fmt.Errorf("assume role %s: %w", roleARN, err)
		}
		creds := out.Credentials
		cfg.Credentials = credentials.NewStaticCredentialsProvider(
			*creds.AccessKeyId, *creds.SecretAccessKey, *creds.SessionToken)
		p.log.Info("assumed cross-account role",
			"account", accountID, "role", roleARN, "expires", *creds.Expiration)
		p.clients[accountID] = accountClients{
			ec2:     ec2.NewFromConfig(cfg),
			rds:     rds.NewFromConfig(cfg),
			expires: *creds.Expiration,
		}
		return p.clients[accountID], nil
	}

	// Home account: base execution-role credentials, effectively no expiry.
	p.clients[accountID] = accountClients{
		ec2:     ec2.NewFromConfig(cfg),
		rds:     rds.NewFromConfig(cfg),
		expires: time.Now().Add(24 * time.Hour),
	}
	return p.clients[accountID], nil
}

// EC2 implements pipeline.ClientProvider.
func (p *SDKClientProvider) EC2(ctx context.Context, accountID, roleARN string) (awsapi.EC2API, error) {
	c, err := p.clientsFor(ctx, accountID, roleARN)
	if err != nil {
		return nil, err
	}
	return &awsapi.EC2Client{Client: c.ec2}, nil
}

// RDS implements pipeline.ClientProvider.
func (p *SDKClientProvider) RDS(ctx context.Context, accountID, roleARN string) (awsapi.RDSAPI, error) {
	c, err := p.clientsFor(ctx, accountID, roleARN)
	if err != nil {
		return nil, err
	}
	return &awsapi.RDSClient{Client: c.rds}, nil
}

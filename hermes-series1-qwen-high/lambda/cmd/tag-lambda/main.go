// Command tag-lambda is the AWS Lambda entrypoint: an SQS event source
// handler that enforces tag compliance on resources created via CloudTrail
// events delivered through EventBridge.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	lambdaevents "github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagpipeline/internal/config"
	"tagpipeline/internal/events"
	"tagpipeline/internal/pipeline"
	"tagpipeline/internal/tagger"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	proc, err := buildProcessor(cfg, logger)
	if err != nil {
		logger.Error("failed to build processor", "err", err)
		os.Exit(1)
	}

	lambda.Start(func(ctx context.Context, ev lambdaevents.SQSEvent) (lambdaevents.SQSEventResponse, error) {
		msgs := make([]pipeline.Message, 0, len(ev.Records))
		for _, r := range ev.Records {
			msgs = append(msgs, pipeline.Message{
				MessageID:     r.MessageId,
				ReceiptHandle: r.ReceiptHandle,
				Body:          r.Body,
			})
		}
		result, err := proc.ProcessBatch(ctx, msgs)
		resp := lambdaevents.SQSEventResponse{}
		for _, f := range result.Failures {
			resp.BatchItemFailures = append(resp.BatchItemFailures, lambdaevents.SQSBatchItemFailure{
				ItemIdentifier: f.MessageID,
			})
		}
		logger.Info("batch processed",
			"records", len(ev.Records),
			"processed", result.Processed,
			"skipped", result.Skipped,
			"failures", len(result.Failures),
			"dryRun", cfg.DryRun)
		return resp, err
	})
}

// buildProcessor wires config, AWS clients (or dry-run stubs) and the
// pipeline processor. Separated from main for testability.
func buildProcessor(cfg config.Config, logger *slog.Logger) (*pipeline.Processor, error) {
	var awsCfg aws.Config
	var err error

	selfAccount := os.Getenv("AWS_ACCOUNT_ID") // set by the deployment

	if cfg.DryRun {
		logger.Info("starting in DRY-RUN mode: no tags will be written",
			"requiredTags", cfg.RequiredTags,
			"accounts", len(cfg.AccountEnvironments))
		return pipeline.NewProcessor(pipeline.ProcessorConfig{
			Environments:   cfg.AccountEnvironments,
			RequiredTags:   cfg.RequiredTags,
			MaxConcurrency: cfg.MaxConcurrency,
			DryRun:         true,
			MaxRetries:     3,
		}, &dryRunApplier{log: logger}, &dryRunApplier{log: logger}, dryRunDescribe, logger)
	}

	awsCfg, err = awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}

	stsClient := sts.NewFromConfig(awsCfg)
	factory := tagger.NewClientFactory(
		stsClient,
		selfAccount,
		func(accountID string) []string { return cfg.AllowedRoles[accountID] },
		cfg.DefaultRoleName,
	)

	ec2Client := ec2.NewFromConfig(awsCfg)
	rdsClient := rds.NewFromConfig(awsCfg)

	describe := func(ctx context.Context, service events.Service, region, account, resourceID string) ([]tagger.Tag, bool, error) {
		switch service {
		case events.ServiceEC2:
			return tagger.DescribeEC2Tags(ctx, ec2Client, region, account, factory, resourceID)
		case events.ServiceRDS:
			return tagger.DescribeRDSTags(ctx, rdsClient, region, account, factory, resourceID)
		default:
			return nil, false, fmt.Errorf("unknown service %q", service)
		}
	}

	return pipeline.NewProcessor(pipeline.ProcessorConfig{
		Environments:   cfg.AccountEnvironments,
		RequiredTags:   cfg.RequiredTags,
		MaxConcurrency: cfg.MaxConcurrency,
		DryRun:         false,
		MaxRetries:     3,
	},
		tagger.NewEC2Applier(factory, ec2Client, false),
		tagger.NewRDSApplier(factory, rdsClient, false),
		describe,
		logger)
}

// dryRunApplier satisfies tagger.Applier without touching AWS.
type dryRunApplier struct {
	log *slog.Logger
}

func (d *dryRunApplier) Apply(ctx context.Context, plan tagger.Plan, region, account string) (tagger.ApplyResult, error) {
	d.log.Info("dry-run: would apply tags",
		"resourceId", plan.ResourceID,
		"region", region,
		"account", account,
		"tags", plan.Desired)
	return tagger.ApplyResult{
		ResourceID: plan.ResourceID,
		TagsAdded:  plan.Desired,
		Conflicts:  plan.Conflicts,
		DryRun:     true,
		Compliant:  len(plan.MissingRequired) == 0,
		MissingReq: plan.MissingRequired,
	}, nil
}

// dryRunDescribe pretends resources exist with no tags.
func dryRunDescribe(ctx context.Context, service events.Service, region, account, resourceID string) ([]tagger.Tag, bool, error) {
	return nil, false, nil
}

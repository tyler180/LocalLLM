// Command tag-compliance-lambda is the AWS Lambda entrypoint. It receives
// SQS events (delivered from EventBridge, which receives CloudTrail
// management events) and enforces tag compliance on EC2, EBS and RDS
// resources.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance-pipeline/internal/awsapi"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load configuration", "error", err)
		os.Exit(1)
	}

	logger.Info("tag compliance pipeline starting",
		"dry_run", cfg.DryRun,
		"max_concurrency", cfg.MaxConcurrency,
		"managed_by", cfg.ManagedBy,
		"accounts_mapped", len(cfg.AccountEnv))

	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		logger.Error("failed to load AWS config", "error", err)
		os.Exit(1)
	}

	stsClient := sts.NewFromConfig(awsCfg)

	// hubAccount is the account this Lambda runs in; resolved from the
	// ambient credentials via STS GetCallerIdentity at cold start.
	hubAccount := resolveHubAccount(context.Background(), stsClient, logger)

	factory := awsapi.NewSDKFactory(
		hubAccount,
		cfg.MemberRoles,
		awsCfg,
		stsClient,
		func(c aws.Config) awsapi.EC2API { return ec2.NewFromConfig(c) },
		func(c aws.Config) awsapi.RDSAPI { return rds.NewFromConfig(c) },
	)

	proc := pipeline.New(cfg, factory, logger)
	lambda.Start(proc.Handler)
}

func resolveHubAccount(ctx context.Context, client *sts.Client, logger *slog.Logger) string {
	out, err := client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		logger.Warn("failed to resolve hub account; cross-account tagging will require explicit role mappings", "error", err)
		return ""
	}
	if out.Account != nil {
		return *out.Account
	}
	return ""
}

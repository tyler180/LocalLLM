// Command tag-compliance is the AWS Lambda entrypoint for the multi-account
// tag compliance pipeline. It consumes CloudTrail resource-creation events
// delivered via EventBridge -> SQS and enforces the environment/managedby/
// createdby tag policy.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/awsclient"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/handler"
	"github.com/example/tag-compliance/internal/pipeline"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		// Config errors are fatal at cold start; Lambda surfaces the failure
		// and CloudWatch alarms on Errors metric fire.
		slog.Error("configuration error", "error", err.Error())
		os.Exit(1)
	}

	logger := handler.Logger(cfg.LogLevel)
	slog.SetDefault(logger)

	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		logger.Error("loading AWS config failed", "error", err.Error())
		os.Exit(1)
	}

	homeEC2 := ec2.NewFromConfig(awsCfg)
	homeRDS := rds.NewFromConfig(awsCfg)
	stsClient := sts.NewFromConfig(awsCfg)

	resolver := awsclient.NewResolvingAccountResolver(
		homeEC2,
		homeRDS,
		stsClient,
		func(c aws.Config) awsclient.EC2API { return ec2.NewFromConfig(c) },
		func(c aws.Config) awsclient.RDSAPI { return rds.NewFromConfig(c) },
		cfg.RoleAllowlist,
		cfg.HomeAccount,
	)

	proc := pipeline.New(cfg, resolver, logger)
	logger.Info("tag-compliance pipeline started",
		"dry_run", cfg.DryRun,
		"max_concurrency", cfg.MaxConcurrency,
		"managed_by", cfg.ManagedBy,
		"mapped_accounts", len(cfg.AccountEnvMap),
		"allowlisted_roles", len(cfg.RoleAllowlist))

	handler.Start(proc)
}

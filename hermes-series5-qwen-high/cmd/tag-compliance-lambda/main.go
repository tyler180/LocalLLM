// Command tag-compliance-lambda is the AWS Lambda entrypoint. It consumes
// SQS messages containing CloudTrail events (delivered via EventBridge) and
// enforces tagging policy on newly created EC2 instances, EBS volumes and
// RDS instances.
//
// Configuration comes from the TAG_COMPLIANCE_CONFIG environment variable
// (JSON, rendered by Terraform). Dry-run is the default; see README.md.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/logging"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
	"github.com/example/tag-compliance-pipeline/internal/remediation"
)

// taggerAdapter widens ClientFactory.Tag's concrete return type to the
// pipeline.TaggerProvider interface.
type taggerAdapter struct{ f *remediation.ClientFactory }

func (a taggerAdapter) Tag(ctx context.Context, account, region string) (remediation.Tagger, error) {
	return a.f.Tag(ctx, account, region)
}

func main() {
	log := logging.New()

	rawCfg := []byte(os.Getenv("TAG_COMPLIANCE_CONFIG"))
	cfg, err := config.Load(rawCfg)
	if err != nil {
		// Fail fast: a misconfigured pipeline must not silently ACK events.
		log.Error("invalid configuration; exiting", "error", err.Error())
		os.Exit(1)
	}
	log.Info("tag compliance lambda starting",
		"dry_run", cfg.IsDryRun(),
		"concurrency", cfg.Concurrency,
		"required_tags", fmt.Sprint(cfg.RequiredTags),
		"pipeline_account", cfg.PipelineAccount)

	stsClient := sts.NewFromConfig(mustBaseConfig(context.Background()))
	factory, err := remediation.NewClientFactory(remediation.ClientFactoryOptions{
		PipelineAccount: cfg.PipelineAccount,
		Roles:           cfg.RoleARNFor,
		NewClients: func(c aws.Config, region string) (remediation.EC2API, remediation.RDSAPI) {
			return ec2.NewFromConfig(c), rds.NewFromConfig(c)
		},
		Assume: func(ctx context.Context, region, roleARN, session string) (aws.Credentials, error) {
			out, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
				RoleArn:         aws.String(roleARN),
				RoleSessionName: aws.String(session),
			})
			if err != nil {
				return aws.Credentials{}, err
			}
			return aws.Credentials{
				AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
				SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
				SessionToken:    aws.ToString(out.Credentials.SessionToken),
			}, nil
		},
	})
	if err != nil {
		log.Error("cannot build client factory; exiting", "error", err.Error())
		os.Exit(1)
	}

	proc := pipeline.New(cfg, log, taggerAdapter{factory})
	lambda.Start(proc.HandleSQSEvent)
}

// mustBaseConfig loads a minimal config for the STS client itself (the
// per-account configs are built inside ClientFactory.Tag).
func mustBaseConfig(ctx context.Context) aws.Config {
	c, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		panic(fmt.Sprintf("load base aws config: %v", err))
	}
	return c
}

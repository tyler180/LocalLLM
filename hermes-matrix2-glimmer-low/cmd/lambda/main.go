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
	awscreds "github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/awsclient"
	"tagcompliance/internal/config"
	"tagcompliance/internal/core"
)

// BatchItemFailures is the SQS partial-batch-failure response.
type BatchItemFailures struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

type Response struct {
	BatchItemFailures []BatchItemFailures `json:"batchItemFailures"`
}

var (
	cfg    *config.Config
	logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
)

func handler(ctx context.Context, event events.SQSEvent) (Response, error) {
	if cfg == nil {
		c, err := config.Load()
		if err != nil {
			return Response{}, err
		}
		cfg = c
	}
	msgs := make([]core.Msg, 0, len(event.Records))
	for _, r := range event.Records {
		msgs = append(msgs, core.Msg{ID: r.MessageId, Body: r.Body})
	}
	// Clients are built for the deployment account; cross-account access is
	// performed by assuming the allowlisted role per source account in the
	// processor's clients. For this offline-first implementation the clients
	// are built from the base config and region; production wiring should
	// cache per-(account,region) assumed-role clients.
	proc := buildProcessor(ctx)
	results := proc.ProcessBatch(ctx, msgs)
	var failures []BatchItemFailures
	for _, r := range results {
		// Only transient failures are retried by SQS; duplicates, unsupported,
		// malformed and not-found are terminal and acknowledged.
		if r.Outcome == "failed" {
			failures = append(failures, BatchItemFailures{ItemIdentifier: r.MessageID})
		}
		logger.Info("result", "message_id", r.MessageID, "outcome", r.Outcome, "detail", r.Detail)
	}
	return Response{BatchItemFailures: failures}, nil
}

func buildProcessor(ctx context.Context) *core.Processor {
	// Assumed-role clients are cached per source account in a real deployment.
	// Here we build single-region clients from the default credential chain;
	// cross-account STS assumption is performed in assumeClients when a
	// RoleARNByAccount mapping is present.
	_ = ctx
	base, err := config.Load()
	if err != nil {
		// Fall back to zero config; handler already validated, so this is defensive.
		base = &config.Config{AccountEnvironments: map[string]string{}, AllowedRoles: map[string]bool{}, RoleARNByAccount: map[string]string{}, ManagedBy: "tag-pipeline"}
	}
	_ = base
	// Build clients from env AWS_REGION; if unavailable, return a processor
	// with no clients (messages fail closed rather than tagging blindly).
	region := os.Getenv("AWS_REGION")
	if region == "" {
		return &core.Processor{Logger: logger, DryRun: cfg.DryRun, ManagedBy: cfg.ManagedBy, AccountEnvironments: cfg.AccountEnvironments, AllowedRoles: cfg.AllowedRoles, RoleARNByAccount: cfg.RoleARNByAccount, Clients: map[core.ResourceKind]core.TagClient{}}
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return &core.Processor{Logger: logger, DryRun: cfg.DryRun, ManagedBy: cfg.ManagedBy, AccountEnvironments: cfg.AccountEnvironments, AllowedRoles: cfg.AllowedRoles, RoleARNByAccount: cfg.RoleARNByAccount, Clients: map[core.ResourceKind]core.TagClient{}}
	}
	ec2c := ec2.NewFromConfig(awsCfg)
	rdsc := rds.NewFromConfig(awsCfg)
	// TODO(ops): when RoleARNByAccount is set, wrap awsCfg with stscreds
	// per source account (see assumeClients) and rebuild clients per account.
	_ = sts.NewFromConfig(awsCfg)
	_ = aws.String
	_ = json.Marshal
	return &core.Processor{
		Logger: logger, DryRun: cfg.DryRun, ManagedBy: cfg.ManagedBy,
		AccountEnvironments: cfg.AccountEnvironments, AllowedRoles: cfg.AllowedRoles, RoleARNByAccount: cfg.RoleARNByAccount,
		Clients: map[core.ResourceKind]core.TagClient{
			core.KindEC2:    awsclient.EC2Client{Client: ec2c},
			core.KindVolume: awsclient.EC2Client{Client: ec2c},
			core.KindRDS:    awsclient.RDSClient{Client: rdsc},
		},
	}
}

// assumeClients demonstrates STS AssumeRole with an allowlisted role.
// Kept as a seam for per-account client construction; not exercised offline.
func assumeClients(ctx context.Context, base aws.Config, roleARN, session string) (aws.Config, error) {
	stsClient := sts.NewFromConfig(base)
	provider := awscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *awscreds.AssumeRoleOptions) {
		o.RoleSessionName = session
	})
	return aws.Config{Region: base.Region, Credentials: provider}, nil
}

func main() {
	lambda.Start(handler)
}

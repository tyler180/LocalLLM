package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance-pipeline/internal/awsclient"
	"github.com/example/tag-compliance-pipeline/internal/handler"
	"github.com/example/tag-compliance-pipeline/internal/tagging"
)

// NOTE: cross-account assumption is handled by Processor via an Assumer in
// tests; production uses the role configured on the Lambda (trusted by the
// allowlisted roles) and the event's account is checked against
// account_environments + allowed_roles before any tagging. For true
// multi-account, run one Lambda per account or assume roles per event via
// an Assumer implementation wired here.
type noopAssumer struct{}

func (noopAssumer) Assume(_ context.Context, _ string) error { return nil }

func main() {
	raw := os.Getenv("PIPELINE_CONFIG")
	if raw == "" {
		slog.Error("PIPELINE_CONFIG missing")
		os.Exit(1)
	}
	cfg, err := handler.ParseConfigJSON([]byte(raw))
	if err != nil {
		slog.Error("bad config", "err", err)
		os.Exit(1)
	}
	_ = json.Marshal
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		slog.Error("aws config", "err", err)
		os.Exit(1)
	}
	_ = awsCfg
	proc := tagging.NewProcessor(cfg, awsclient.Client{EC2: ec2.NewFromConfig(awsCfg), RDS: rds.NewFromConfig(awsCfg), STS: sts.NewFromConfig(awsCfg)}, noopAssumer{}, slog.Default())
	h := handler.Handler{Proc: proc}
	lambda.Start(h.Handle)
}

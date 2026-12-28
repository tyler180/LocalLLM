// Command tag-enforcer is the Lambda entrypoint. It reads configuration from
// the environment, builds AWS SDK v2 clients, and hands SQS batches to the
// pipeline. Failure semantics are documented in the README: transient
// failures are returned via Lambda's partial batch item failures so SQS
// redelivers; permanent failures are logged and dropped.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	sdkconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagenforcer/internal/awsapi"
	"tagenforcer/internal/config"
	"tagenforcer/internal/handler"
	"tagenforcer/internal/pipeline"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := sdkconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		logger.Error("config_load_failed", "error", err)
		os.Exit(1)
	}

	appCfg, err := config.LoadFromEnv(os.Getenv)
	if err != nil {
		logger.Error("config_invalid", "error", err)
		os.Exit(1)
	}

	ownAccount := appCfg.OwnAccount
	if ownAccount == "" {
		// Best-effort: resolve from STS at cold start. If this fails we run in
		// single-account mode with empty own account.
		if out, err := sts.NewFromConfig(cfg).GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{}); err == nil && out.Account != nil {
			ownAccount = *out.Account
		}
	}

	region := cfg.Region

	resolver := awsapi.NewRoleResolver(
		cfg,
		ownAccount,
		appCfg.AssumeRoleName,
		appCfg.SessionName,
		appCfg.AllowedRoleNames,
		region,
		sts.NewFromConfig(cfg),
		awsapi.SDKClientFactory,
	)

	proc := pipeline.New(appCfg, resolver, logger)
	h := handler.New(appCfg, proc, logger)

	lambda.Start(h.Handle)
}

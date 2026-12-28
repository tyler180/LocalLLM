package main

import (
	"context"
	"fmt"
	"log/slog"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/example/tag-compliance-pipeline/internal/awsclient"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/handler"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// newProcessor wires config, AWS clients, planner and applier.
func newProcessor(ctx context.Context, cfg *config.Config, log *slog.Logger) (*handler.Processor, error) {
	baseCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	credCache := awsclient.NewCredentialCache(ctx, baseCfg)
	client := awsclient.NewClients(credCache)

	planner := &tagger.Planner{
		EnvironmentFn:  cfg.EnvironmentFor,
		ManagedByValue: cfg.ManagedByValue,
		RequiredTags:   cfg.RequiredTags,
		DryRun:         cfg.DryRun,
	}
	applier := &tagger.Applier{
		Client:      client,
		DryRun:      cfg.DryRun,
		MaxAttempts: cfg.MaxAttempts,
	}
	return &handler.Processor{
		Cfg:     cfg,
		Log:     log,
		Planner: planner,
		Applier: applier,
		Client:  client,
	}, nil
}

// Command tag-compliance-lambda is the SQS-triggered AWS Lambda entrypoint.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/handler"
	"github.com/example/tag-compliance-pipeline/internal/logging"
)

func main() {
	log := logging.Default()
	if err := run(log); err != nil {
		log.Error("fatal", "error", err.Error())
		os.Exit(1)
	}
}

// run builds the processor and starts the Lambda runtime loop. Split out so
// future commands (e.g. a backfill CLI) can reuse the wiring.
func run(log *slog.Logger) error {
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log.Info("config_loaded",
		"dryRun", cfg.DryRun,
		"maxConcurrency", cfg.MaxConcurrency,
		"lambdaAccount", cfg.LambdaAccountID,
	)

	p, err := newProcessor(ctx, cfg, log)
	if err != nil {
		return err
	}
	handler.StartLambda(p)
	return nil
}

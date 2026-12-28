package main

import (
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"

	"tagcompliance/internal/awsclient"
	"tagcompliance/internal/config"
	"tagcompliance/internal/handler"
	"tagcompliance/internal/tagging"
)

// Entry point: SQS -> Lambda (partial batch failure reporting) -> assumed
// role in the source account -> EC2/RDS tagging. Dry-run by default; see
// README.md for the retry / DLQ semantics.
func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := config.Load()
	if err != nil {
		log.Error("invalid configuration", "error", err.Error())
		os.Exit(1)
	}
	factory := awsclient.NewFactory(cfg, log)
	processor := tagging.NewProcessor(cfg, factory, log)
	h := handler.New(cfg, processor, log)
	log.Info("tag-compliance lambda starting",
		"dry_run", cfg.DryRun, "managedby", cfg.ManagedBy,
		"max_concurrency", cfg.MaxConcurrency,
		"mapped_accounts", len(cfg.AccountEnvironments),
		"allowlisted_accounts", len(cfg.CrossAccountRoles))
	lambda.Start(h.Handle)
}

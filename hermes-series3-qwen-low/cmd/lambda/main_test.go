package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	sqsevents "github.com/aws/aws-lambda-go/events"

	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/pipeline"
	"github.com/example/tag-compliance-pipeline/internal/policy"
	"github.com/example/tag-compliance-pipeline/internal/taggertest"
)

func testProcessor(t *testing.T, fake *taggertest.FakeTagger, dryRun bool) *pipeline.Processor {
	t.Helper()
	cfg := &policy.Config{
		EnvironmentByAccount: map[string]string{
			"111111111111": "dev",
			"222222222222": "qa",
			"333333333333": "prod",
		},
		AllowedEnvironments:      policy.DefaultAllowedEnvironments(),
		ManagedByValue:           "platform-team",
		CrossAccountRoleTemplate: "arn:aws:iam::%s:role/TagComplianceRole",
		MaxConcurrency:           5,
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return pipeline.NewProcessor(cfg, taggertest.NewFakeFactory(fake), logger, dryRun, 5)
}

func sqsRecord(id, body string) sqsevents.SQSMessage {
	return sqsevents.SQSMessage{MessageId: id, Body: body}
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return string(data)
}

// TestHandleBatchMixedSuccessAndFailure: a batch containing a throttled
// event, a malformed message, and an ASG event produces exactly one batch
// item failure (the throttled one); everything else is acked. Redelivery of
// the failed message reprocesses instead of dup-acking.
func TestHandleBatchMixedSuccessAndFailure(t *testing.T) {
	fake := taggertest.NewFakeTagger()
	proc := testProcessor(t, fake, false)

	multi := loadFixture(t, "runinstances_multi.json")
	asg := loadFixture(t, "runinstances_asg.json")
	malformed := loadFixture(t, "malformed.txt")

	fake.AddErr = taggertest.ThrottleError()

	batch := sqsevents.SQSEvent{Records: []sqsevents.SQSMessage{
		sqsRecord("m-good", multi),
		sqsRecord("m-malformed", malformed),
		sqsRecord("m-asg", asg),
	}}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	resp, err := handleBatch(context.Background(), proc, logger, batch)
	if err != nil {
		t.Fatalf("handleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 1 {
		t.Fatalf("failures = %+v, want exactly 1 (throttled multi)", resp.BatchItemFailures)
	}
	if resp.BatchItemFailures[0].ItemIdentifier != "m-good" {
		t.Errorf("failed message = %s, want m-good", resp.BatchItemFailures[0].ItemIdentifier)
	}

	// Clear the throttle and redeliver only the failed message.
	fake.AddErr = nil
	redeliver := sqsevents.SQSEvent{Records: []sqsevents.SQSMessage{sqsRecord("m-good", multi)}}
	resp2, err := handleBatch(context.Background(), proc, logger, redeliver)
	if err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if len(resp2.BatchItemFailures) != 0 {
		t.Errorf("redelivery failures = %+v, want none", resp2.BatchItemFailures)
	}
	tagged := 0
	for _, a := range fake.Added {
		if a.Kind == events.KindInstance {
			tagged++
		}
	}
	if tagged != 3 {
		t.Errorf("tagged instances = %d, want 3", tagged)
	}
}

// TestHandleBatchAllGood: no failures means empty BatchItemFailures and no
// error; dry run writes nothing.
func TestHandleBatchAllGood(t *testing.T) {
	fake := taggertest.NewFakeTagger()
	proc := testProcessor(t, fake, true) // dry run

	batch := sqsevents.SQSEvent{Records: []sqsevents.SQSMessage{
		sqsRecord("m1", loadFixture(t, "createvolume.json")),
		sqsRecord("m2", loadFixture(t, "createdbinstance.json")),
		sqsRecord("m3", loadFixture(t, "runinstances_asg.json")),
	}}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	resp, err := handleBatch(context.Background(), proc, logger, batch)
	if err != nil {
		t.Fatalf("handleBatch: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("failures = %+v, want none", resp.BatchItemFailures)
	}
	if _, adds := fake.Counts(); adds != 0 {
		t.Errorf("dry run wrote %d tag batches", adds)
	}
}

func TestConfigFromEnvDefaults(t *testing.T) {
	t.Setenv("TAG_ENVIRONMENT_MAP", "111111111111=dev,333333333333=prod")
	t.Setenv("TAG_MANAGEDBY_VALUE", "platform-team")
	t.Setenv("TAG_CROSS_ACCOUNT_ROLE", "arn:aws:iam::%s:role/TagComplianceRole")
	t.Setenv("TAG_HOME_ACCOUNT", "111111111111")
	t.Setenv("TAG_DRY_RUN", "")
	t.Setenv("TAG_MAX_CONCURRENCY", "")

	cfg, home, dryRun, maxConc, err := configFromEnv()
	if err != nil {
		t.Fatalf("configFromEnv: %v", err)
	}
	if !dryRun {
		t.Error("dry run must default to true")
	}
	if maxConc != 5 {
		t.Errorf("max concurrency = %d, want 5", maxConc)
	}
	if home != "111111111111" {
		t.Errorf("home = %s", home)
	}
	if cfg.EnvironmentByAccount["333333333333"] != "prod" {
		t.Errorf("env map = %v", cfg.EnvironmentByAccount)
	}
}

func TestConfigFromEnvValidation(t *testing.T) {
	t.Setenv("TAG_ENVIRONMENT_MAP", "111111111111=staging")
	t.Setenv("TAG_MANAGEDBY_VALUE", "platform-team")
	t.Setenv("TAG_CROSS_ACCOUNT_ROLE", "arn:aws:iam::%s:role/R")
	if _, _, _, _, err := configFromEnv(); err == nil {
		t.Fatal("expected validation error for non dev/qa/prod environment")
	} else if !strings.Contains(err.Error(), "staging") {
		t.Errorf("error should name the bad environment: %v", err)
	}
}

func TestConfigFromEnvMissingManagedBy(t *testing.T) {
	t.Setenv("TAG_ENVIRONMENT_MAP", "111111111111=dev")
	t.Setenv("TAG_MANAGEDBY_VALUE", "")
	t.Setenv("TAG_CROSS_ACCOUNT_ROLE", "arn:aws:iam::%s:role/R")
	if _, _, _, _, err := configFromEnv(); err == nil {
		t.Fatal("expected error when managedby value missing")
	}
}
